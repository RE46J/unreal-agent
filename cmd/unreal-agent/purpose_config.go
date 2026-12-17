package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"slices"

	"github.com/unreallabsai/unreal-agent/cmd/internal/orchestration"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

type purposeConfig = orchestration.Config
type purposeDefinition = orchestration.Purpose

// Initial names are examples, not runtime roles. The stable ID survives edits.
func initialPurposes() purposeConfig {
	return purposeConfig{Version: 1, Purposes: []purposeDefinition{
		{ID: "main", Name: "メイン統括", Role: "main", Description: "全体の進行と利用者との対話"},
		{ID: "implementation-lead", Name: "実装統括", Role: "lead", Description: "担当範囲の分解、並行作業と受入"},
		{ID: "implementation", Name: "通常実装", Role: "worker", Description: "実装と自己検証"},
		{ID: "review", Name: "通常レビュー", Role: "worker", Description: "成果物を独立して確認"},
		{ID: "critical-review", Name: "重要レビュー", Role: "worker", Description: "仕様や影響範囲、重要な回帰の検証"},
		{ID: "problem-solving", Name: "高度な問題解決", Role: "worker", Description: "難しい原因究明や設計判断"},
		{ID: "ideas", Name: "別解・アイデア検討", Role: "worker", Description: "ほかの解決方法の検討"},
		{ID: "collection", Name: "情報収集", Role: "collector", Description: "資料や事実の収集"},
	}}
}

// Separate suffix avoids both V1/V2 strict decoding and the all-sessions glob.
// All reads see complete snapshots. Writers share the existing role lock.
func (s subagentModelScope) purposeFile(id session.ID) string {
	if id == "" {
		return s.defaultFile + ".purposes"
	}
	return s.file(id) + ".purposes"
}
func readPurposeConfig(path string) (purposeConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return purposeConfig{}, err
	}
	var cfg purposeConfig
	if json.Unmarshal(data, &cfg, json.RejectUnknownMembers(true)) != nil || cfg.Validate() != nil {
		return purposeConfig{}, errors.New("用途設定を読み取れません。保存済みファイルは変更していません")
	}
	return cfg, nil
}
func writePurposeConfig(path string, cfg purposeConfig) error {
	tmp, err := prepareSettingsFile(path, cfg)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	return os.Rename(tmp, path)
}
func (s subagentModelScope) seedPurposes(id session.ID) error {
	if id == "" || s.defaultFile == "" {
		return nil
	}
	if _, err := os.Stat(s.purposeFile(id)); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_, err := s.purposes(context.Background(), id)
	return err
}
func (s subagentModelScope) purposes(ctx context.Context, id session.ID) (purposeConfig, error) {
	if s.defaultFile == "" {
		return initialPurposes(), nil
	}
	if s.parent != "" {
		id = s.parent
	} else if id == "" {
		if owner, ok := host.SessionFromContext(ctx); ok {
			id = owner.ID
		}
	}
	path := s.purposeFile(id)
	cfg, err := readPurposeConfig(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return cfg, err
	}
	if id == "" {
		return initialPurposes(), nil
	}
	err = s.locked(func() error {
		cfg, err = readPurposeConfig(path)
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		// Already established V1/V2 Sessions never adopt new defaults on upgrade.
		if _, err = os.Stat(s.file(id)); err == nil {
			cfg = initialPurposes()
		} else if errors.Is(err, fs.ErrNotExist) {
			cfg, err = readPurposeConfig(s.purposeFile(""))
			if errors.Is(err, fs.ErrNotExist) {
				cfg = initialPurposes()
			} else if err != nil {
				return err
			}
		} else {
			return err
		}
		return writePurposeConfig(path, cfg)
	})
	return cfg, err
}

var errPurposeEdit = errors.New("用途設定は別の端末で変更されました。開き直して確認してください")

func (s subagentModelScope) savePurposes(id session.ID, cfg purposeConfig) (purposeConfig, error) {
	if err := cfg.Validate(); err != nil {
		return purposeConfig{}, err
	}
	path := s.purposeFile(id)
	err := s.locked(func() error {
		prev, err := readPurposeConfig(path)
		if errors.Is(err, fs.ErrNotExist) && id == "" {
			prev = initialPurposes()
		} else if err != nil {
			return err
		}
		if prev.Revision != cfg.Revision {
			return errPurposeEdit
		}
		for _, old := range prev.Purposes {
			if !slices.ContainsFunc(cfg.Purposes, func(p purposeDefinition) bool { return p.ID == old.ID }) {
				return errors.New("過去の用途は削除せず無効にしてください")
			}
		}
		cfg.Revision++
		return writePurposeConfig(path, cfg)
	})
	return cfg, err
}
