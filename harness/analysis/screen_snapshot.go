package analysis

import (
	"context"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// ScreenLifetime bounds one observation, including visits to other sheets.
const ScreenLifetime = 30 * time.Second

// A terminal reuses its observation time only while both live versions
// remain unchanged. Share the common input, never send adjacent sheets or
// retain one full report per sheet. Normal reads and exports bypass this.
type screenSnapshot struct {
	data    TreeData
	rows    []viewer.Row
	expires time.Time
	timer   *time.Timer
}

func (s *screenSnapshot) matches(root session.ID, at time.Time, rows []viewer.Row) bool {
	if s == nil || s.data.Report.Session != root || !s.data.Report.At.Equal(at) ||
		len(s.rows) != len(rows) || !time.Now().Before(s.expires) {
		return false
	}
	for i, row := range rows {
		prev := s.rows[i]
		if prev.ID != row.ID || prev.Runtime != row.Runtime || !prev.LastActivityAt.Equal(row.LastActivityAt) {
			return false
		}
	}
	return true
}

// ReadScreen projects a read-only sheet. At most one observation is held by
// the serving reader, and it expires even if the terminal disconnects.
func (r *TreeReader) ReadScreen(ctx context.Context, root session.ID, at time.Time, rows []viewer.Row, progress func([]session.ID) host.ModelProgress, view viewer.AnalysisView) (TreeData, error) {
	if err := ctx.Err(); err != nil {
		return TreeData{}, err
	}
	share := view.Snapshot && !at.IsZero()
	if share {
		r.mu.Lock()
		s := r.sheet
		r.mu.Unlock()
		if s.matches(root, at, rows) {
			return s.data.Screen(view), nil
		}
	}
	d, err := r.read(ctx, root, at, rows, progress, screenRead)
	if err != nil {
		return TreeData{}, err
	}
	if err := ctx.Err(); err != nil {
		return TreeData{}, err
	}
	if share {
		// Drop the large per-request, per-agent and activity histories.
		// These have already contributed to the dashboard and work links.
		p := &d.Report
		p.Tree.Sessions = nil
		p.Activities, p.Compactions, p.Agents, p.Context = nil, nil, nil, nil
		p.Errors = Errors{}
		s := &screenSnapshot{data: d, rows: make([]viewer.Row, len(rows))}
		for i, row := range rows {
			s.rows[i] = viewer.Row{ID: row.ID, Runtime: row.Runtime, LastActivityAt: row.LastActivityAt}
		}
		r.mu.Lock()
		if r.sheet != nil {
			r.sheet.timer.Stop()
		}
		r.sheet = s
		s.expires = time.Now().Add(ScreenLifetime)
		s.timer = time.AfterFunc(ScreenLifetime, func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.sheet == s {
				r.sheet = nil
			}
		})
		r.mu.Unlock()
	}
	return d.Screen(view), nil
}
