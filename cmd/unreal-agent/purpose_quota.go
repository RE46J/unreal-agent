package main

import (
	"context"
	"errors"
	"net/http"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// A refuse-before-stream subscription limit is safe to hand back to the
// existing usage wait. A generic 429, a CLI exit or an interrupted stream is
// insufficient evidence: work may already have taken place.
func rejectedForQuota(response llm.Response, err error) bool {
	var e *provider.Error
	if len(response.Output) > 0 || !errors.As(err, &e) || e.Diagnostic == nil {
		return false
	}
	d := e.Diagnostic.Safe()
	_, limited := e.UsageLimitReset()
	return limited && d.Stage == "http_status" && d.Status == http.StatusTooManyRequests
}

func mainAlternatives(cfg purposeConfig, active sessionstore.RuntimeSelection) []subagentModelChoice {
	for _, p := range cfg.Purposes {
		if p.ID != "main" || p.Disabled {
			continue
		}
		for i, c := range p.Candidates {
			if c.Provider != active.Provider || c.Model != active.Model || c.Effort != active.Effort || c.Fast != active.Fast {
				continue
			}
			if i > 0 && !c.AllowFallback {
				return nil
			}
			var out []subagentModelChoice
			for _, next := range p.Candidates[i+1:] {
				if next.AllowFallback {
					out = append(out, next)
				}
			}
			return out
		}
	}
	return nil
}

// Never replay the inference here. Schedule one ordinary runtime selection;
// the coordinator owns resuming the waiting input at a safe boundary.
func (h modelUI) selectAfterQuota(ctx context.Context, owner *host.Session, active sessionstore.RuntimeSelection) {
	if ctx.Err() != nil || h.subagentModel.defaultFile == "" {
		return
	}
	cfg, err := h.subagentModel.purposes(ctx, owner.ID)
	if err != nil {
		return
	}
	for _, c := range mainAlternatives(cfg, active) {
		if ctx.Err() != nil {
			return
		}
		m, ok := h.validateSubagentChoice(ctx, c, &modelReply{})
		if !ok || m.ID != c.Model || !m.AllowsEffort(c.Effort) {
			continue
		}
		choice := sessionstore.RuntimeSelection{Version: 1, RequestID: uuid.New().String(), Provider: c.Provider, Model: c.Model, Name: viewer.SafeText(m.Name), ContextWindow: m.ContextWindow, Effort: c.Effort, Fast: c.Fast}
		choice, err = h.runtime.BindSelection(choice)
		if err != nil {
			return
		}
		// Catalog discovery can take time. A changed policy or manual selection
		// takes precedence over the automatic request.
		_ = h.subagentModel.withMainGrant(owner.ID, cfg.Revision, choice, func() error {
			return owner.SelectRuntime(ctx, owner.Generation, active.Revision, choice)
		})
		return
	}
}

// Serialize the final permission check and selection request with edits from
// other terminals. Provider discovery and catalog reads stay outside this lock.
func (s subagentModelScope) withMainGrant(id session.ID, revision uint64, choice sessionstore.RuntimeSelection, apply func() error) error {
	if s.defaultFile == "" || id == "" {
		return host.ErrConflict
	}
	return s.locked(func() error {
		cfg, err := readPurposeConfig(s.purposeFile(id))
		if err != nil || cfg.Revision != revision {
			return host.ErrConflict
		}
		for _, p := range cfg.Purposes {
			if p.ID != "main" || p.Disabled {
				continue
			}
			for i, c := range p.Candidates {
				if i > 0 && c.AllowFallback && c.Provider == choice.Provider && c.Model == choice.Model && c.Effort == choice.Effort && c.Fast == choice.Fast {
					return apply()
				}
			}
		}
		return host.ErrConflict
	})
}
