package subagent

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/operation"
)

func (m *Manager) inspectChildren(ctx context.Context, p Plan) (string, error) {
	if m.usage == nil {
		return "No children in this Session.", nil
	}
	if p.Handle != "" {
		if _, err := m.ownedChild(p.Handle); err != nil {
			return "", err
		}
	}
	wait := time.Duration(min(int64(p.WaitSeconds), math.MaxInt64/int64(time.Second))) * time.Second
	if p.WaitSeconds == 0 {
		wait = 30 * time.Second
	}
	deadline := time.Now().Add(wait)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var watched map[operation.ID]bool
	for {
		children, err := m.usage.topChildren(ctx, p.ParentID)
		if err != nil {
			return "", err
		}
		if p.Action == "wait" && p.Handle == "" && watched == nil {
			watched = make(map[operation.ID]bool)
			for _, row := range children {
				if !terminalStatus(operation.Status(row.State)) {
					watched[row.Handle] = true
				}
			}
		}
		var lines []string
		var ready bool
		for _, row := range children {
			if p.Handle != "" && p.Handle != row.Handle ||
				p.Template != "" && p.Template != "*" && p.Template != row.Template ||
				len(watched) > 0 && !watched[row.Handle] {
				continue
			}
			ended := terminalStatus(operation.Status(row.State))
			if p.Action == "list" && !p.InspectAll && ended {
				continue
			}
			line := fmt.Sprintf("%s · %s · %s · %s", row.Handle, row.State, row.UsageText(), row.Title)
			if p.Action != "list" {
				attempt, rework := m.config.Owner.ChildAttempt(row.Handle)
				if rework > 0 {
					line += fmt.Sprintf(" · rework %d", rework)
				}
				if op, ok := m.config.Owner.Operation(attempt); ok {
					if handle, err := DecodeHandle(op); err == nil {
						if handle.Finish != nil {
							line += "\n" + handle.Finish.Result.Summary
						}
						for _, a := range handle.Approvals {
							line += fmt.Sprintf("\nApproval needed: %s %s %s", a.ID, a.Tool, a.Scope)
							ready = true
						}
					}
				}
			}
			lines = append(lines, line)
			ready = ready || ended
		}
		if len(lines) == 0 {
			return "No matching children in this Session.", nil
		}
		if p.Action != "wait" || ready || !time.Now().Before(deadline) {
			return strings.Join(lines, "\n"), nil
		}
		select {
		case <-ctx.Done():
			return "", context.Cause(ctx)
		case <-ticker.C:
		}
	}
}
