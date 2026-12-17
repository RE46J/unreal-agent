package main

import (
	"context"
	"errors"
	"slices"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// A read returns a snapshot, not a reference to the defaults file. Saving
// changes the chosen scope only; switching the root still uses model.select.
func (h modelUI) purposeSettings(ctx context.Context, owner *host.Session, q modelRequest, out *modelReply) {
	if h.subagentModel.defaultFile == "" {
		out.Error = "用途設定の保存先が設定されていません"
		return
	}
	if q.Generation == "" || q.Generation != owner.Generation {
		out.Error = "セッションが切り替わりました。再度 /model を開いてください"
		return
	}
	id := owner.ID
	if q.PurposeDefaults {
		id = ""
	}
	current, err := h.subagentModel.purposes(ctx, id)
	if err != nil {
		out.Error = "用途設定を読み取れません。保存済みの設定は保持されています"
		return
	}
	if next := q.PurposeSettings; next != nil {
		if err := next.Validate(); err != nil {
			out.Error = err.Error()
			return
		}
		if next.Revision != current.Revision {
			out.Error = errPurposeEdit.Error()
			return
		}
		// Existing unavailable entries can be kept or removed. Only newly chosen
		// combinations require a live catalog. Never try the next route implicitly.
		checked := map[subagentModelChoice]bool{}
		for _, p := range next.Purposes {
			var old []subagentModelChoice
			for _, prev := range current.Purposes {
				if prev.ID == p.ID {
					old = prev.Candidates
					break
				}
			}
			for rank, candidate := range p.Candidates {
				promoted := rank == 0 && (len(old) == 0 || old[0] != candidate)
				// Revoking permission is always possible, including while offline.
				prior := candidate
				prior.AllowFallback = true
				if checked[candidate] || !promoted && (slices.Contains(old, candidate) || !candidate.AllowFallback && slices.Contains(old, prior)) {
					continue
				}
				if _, ok := h.validateSubagentChoice(ctx, candidate, out); !ok {
					out.Error = viewer.SafeText(p.Name+" · "+candidate.Provider+" / "+candidate.Model) + " を選択できません"
					return
				}
				checked[candidate] = true
			}
		}
		if ctx.Err() != nil {
			out.Error = "保存を中止しました"
			return
		}
		current, err = h.subagentModel.savePurposes(id, *next)
		if errors.Is(err, errPurposeEdit) {
			out.Error = err.Error()
			return
		}
		if err != nil {
			out.Error = "用途設定を保存できません。保存先と設定内容を確認してください"
			return
		}
	}
	out.PurposeSettings = &current
	out.SubagentRoles = map[string]sessionstore.RuntimeSelection{}
	var legacy subagentModel
	if q.PurposeDefaults {
		legacy, err = readSubagentModel(h.subagentModel.defaultFile)
	} else {
		legacy, err = h.subagentModel.read(ctx, owner.ID)
	}
	if err == nil {
		for _, role := range subagentRoleGroups {
			c := legacy.choice(role)
			out.SubagentRoles[role] = sessionstore.RuntimeSelection{Version: 1, Provider: c.Provider, Model: c.Model, Effort: c.Effort, Fast: c.Fast}
		}
	}
	if active, _ := owner.RuntimeSelection(); active != nil && !q.PurposeDefaults {
		out.SubagentRoles["main"] = sessionstore.RuntimeSelection{Version: 1, Provider: active.Provider, Model: active.Model, Effort: active.Effort, Fast: active.Fast}
	}
}
