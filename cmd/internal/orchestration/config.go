// Package orchestration defines the nonsecret settings shared by the Host
// and its interactive editor. Session ownership and storage stay in the Host.
package orchestration

import (
	"errors"
	"slices"
	"strings"
	"unicode"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// Choice is wire-compatible with the original V2 subagent role selections.
type Choice struct {
	Provider      string
	Model         string              `json:",omitzero"`
	Effort        llm.ReasoningEffort `json:",omitzero"`
	Fast          bool                `json:",omitzero"`
	AllowFallback bool                `json:",omitzero"`
}

type Purpose struct {
	ID           string
	Name         string
	Description  string `json:",omitzero"`
	Role         string
	Disabled     bool     `json:",omitzero"`
	Candidates   []Choice `json:",omitempty"`
	Parents      []string `json:",omitempty"`
	MaxActive    int      `json:",omitzero"`
	MaxPerParent int      `json:",omitzero"`
}

// Review lists the participating purpose IDs in display order. These roles
// collaborate, whereas candidates within a single role are alternatives.
type Review struct {
	Name    string
	Members []string
}

type Config struct {
	Version  int
	Revision uint64
	Purposes []Purpose
	Reviews  []Review `json:",omitempty"`
}

func (c Config) Clone() Config {
	c.Purposes = slices.Clone(c.Purposes)
	for i := range c.Purposes {
		c.Purposes[i].Candidates = slices.Clone(c.Purposes[i].Candidates)
		c.Purposes[i].Parents = slices.Clone(c.Purposes[i].Parents)
	}
	c.Reviews = slices.Clone(c.Reviews)
	for i := range c.Reviews {
		c.Reviews[i].Members = slices.Clone(c.Reviews[i].Members)
	}
	return c
}

func (c Config) Validate() error {
	if c.Version != 1 {
		return errors.New("未対応の用途設定形式です")
	}
	seen := map[string]string{}
	enabled := make(map[string]string, len(c.Purposes))
	valid := func(v string) bool { return v == strings.TrimSpace(v) && strings.IndexFunc(v, unicode.IsControl) < 0 }
	for _, p := range c.Purposes {
		if p.ID == "" || p.Name == "" || !valid(p.Name) || !valid(p.Description) || strings.IndexFunc(p.ID, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_')
		}) >= 0 {
			return errors.New("用途の識別子、名前、説明を確認してください")
		}
		if seen[p.ID] != "" {
			return errors.New("用途名または識別子が重複しています")
		}
		seen[p.ID] = p.ID
		if !p.Disabled {
			enabled[p.ID] = p.Role
		}
		name := strings.ToLower(p.Name)
		if seen[name] != "" && seen[name] != p.ID {
			return errors.New("ほかの用途と異なる名前を指定してください")
		}
		seen[name] = p.ID
		if p.ID == "main" {
			if p.Role != "main" || p.Disabled {
				return errors.New("メイン統括を無効にしたり、実行種類を変更したりできません")
			}
		} else if p.Role != "lead" && p.Role != "worker" && p.Role != "collector" {
			return errors.New("実行種類を指定してください")
		}
		rows := map[[2]string]bool{}
		for _, candidate := range p.Candidates {
			pair := [2]string{candidate.Provider, candidate.Model}
			if pair[0] == "" || pair[1] == "" || !valid(pair[0]) || !valid(pair[1]) || rows[pair] {
				return errors.New("同じ接続のモデルは一度だけ指定できます")
			}
			if candidate.Fast && candidate.Provider != "openai-codex" || candidate.Effort != "" && (!candidate.Effort.Valid() || candidate.Effort == llm.ReasoningEffortUltra) {
				return errors.New("モデルの強度と Fast 設定を確認してください")
			}
			rows[pair] = true
		}
	}
	if enabled["main"] == "" {
		return errors.New("メイン統括の設定がありません")
	}
	// Resolve by stable ID after all roles have been read. Moving a role
	// before its parent in the editor must not change the allowed graph.
	for _, p := range c.Purposes {
		if p.MaxActive < 0 || p.MaxPerParent < 0 {
			return errors.New("同時実行上限には0以上の数を指定してください")
		}
		if p.Role == "main" && (len(p.Parents) != 0 || p.MaxActive != 0 || p.MaxPerParent != 0) {
			return errors.New("メイン統括に親や同時実行上限は設定できません")
		}
		parents := make(map[string]bool, len(p.Parents))
		for _, id := range p.Parents {
			if parents[id] {
				return errors.New("同じ親を複数回指定できません")
			}
			parents[id] = true
			switch enabled[id] {
			case "main":
			case "lead":
				if p.Role == "lead" {
					return errors.New("統括の親にはメイン統括を指定してください")
				}
			default:
				return errors.New("親には有効なメイン統括または統括を指定してください")
			}
		}
	}
	names := make(map[string]bool, len(c.Reviews))
	for _, review := range c.Reviews {
		if review.Name == "" || !valid(review.Name) {
			return errors.New("レビュー名を入力し、前後の空白や制御文字を取り除いてください")
		}
		name := strings.ToLower(review.Name)
		if names[name] {
			return errors.New("レビュー名が重複しています")
		}
		names[name] = true
		if len(review.Members) == 0 {
			return errors.New("レビュー担当を1つ以上選んでください")
		}
		members := make(map[string]bool, len(review.Members))
		for _, id := range review.Members {
			if enabled[id] == "" {
				return errors.New("レビュー担当には有効な用途を選んでください")
			}
			if members[id] {
				return errors.New("同じレビューに同じ用途を複数回指定できません")
			}
			members[id] = true
		}
	}
	return nil
}

// Settings includes the current legacy choices exclusively for display.
type Settings struct {
	Config    Config
	Inherited map[string]Choice
}
