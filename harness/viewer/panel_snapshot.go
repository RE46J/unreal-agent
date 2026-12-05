package viewer

import (
	"slices"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// PanelSnapshot exposes existing frontend projection data to terminal layouts.
// It adds no Host/gateway fields, canonical records, controls, or ownership.
type PanelSnapshot struct {
	Version            uint64
	ParentID, Selected session.ID
	Rows               []Row
	SubscriptionUsage  llm.SubscriptionObservations
	Transcript         *host.HistoryPage // items and their payloads are read-only
	TranscriptAfter    sessionstore.Sequence
	Problem            string
	Retry              bool
}

func (p *Panel) Snapshot(now time.Time) PanelSnapshot {
	rows, version := p.client.Model.RowsVersion(now)
	s := PanelSnapshot{ParentID: p.parent, Selected: p.client.Model.Selected(), Rows: rows}
	p.mu.Lock()
	defer p.mu.Unlock()
	s.Problem = p.problem
	s.Retry = p.retry != nil
	s.SubscriptionUsage = p.subscriptionUsage.Clone()
	if p.snapshotVersion == 0 || p.snapshotModelVersion != version || p.snapshotSelected != s.Selected || p.snapshotProblem != s.Problem || p.snapshotRetry != s.Retry || p.snapshotPageVersion != p.transcriptVersion {
		p.snapshotVersion++
		p.snapshotModelVersion, p.snapshotSelected, p.snapshotProblem, p.snapshotRetry, p.snapshotPageVersion = version, s.Selected, s.Problem, s.Retry, p.transcriptVersion
	}
	s.Version = p.snapshotVersion
	if p.transcript != nil && p.transcriptID == s.Selected {
		// Give each snapshot its own page header, but share the immutable
		// reader-owned items instead of decoding the same page every redraw.
		page := *p.transcript
		page.Items = slices.Clip(page.Items)
		s.Transcript, s.TranscriptAfter = &page, p.transcriptAfter
	}
	return s
}

// Caller holds Panel.mu. History readers return a page owned by the caller.
func (p *Panel) setTranscriptLocked(page *host.HistoryPage, id session.ID, after sessionstore.Sequence) {
	p.transcript, p.transcriptID, p.transcriptAfter = page, id, after
	p.transcriptVersion++
	var slots int
	if page != nil {
		slots = cap(page.Items)
	}
	p.transcriptSlots.Store(int64(slots))
}
