package tui

import (
	"context"
	"errors"
	"fmt"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"slices"
	"strings"
	"time"
)

// A fetch belongs to this dialog only. Closing it abandons its result rather
// than letting a slow directory overwrite a different picker.
type loginModels struct {
	fetched    []string
	fresh      map[string]bool
	when       time.Time
	selected   []string
	candidates []string
	message    string
	cancel     context.CancelFunc
}

func (m *loginModels) stop() {
	if m.cancel != nil {
		m.cancel()
		m.cancel = nil
	}
}

type catalogReply struct {
	ids []string
	err error
}

func (f *loginFlow) openCatalog(store ConnectionStore) {
	f.models = loginModels{}
	if d, ok := store.(modelDirectory); ok {
		f.models.fetched, f.models.when = d.CachedModels(*f.profile)
	}
	f.show(loginList)
}
func (f *loginFlow) beginFetch(store ConnectionStore) (string, error) {
	if _, ok := store.(modelDirectory); !ok {
		f.show(loginManual)
		return "", nil
	}
	return "fetch", nil
}
func (f *loginFlow) fetch(ctx context.Context, store ConnectionStore) <-chan catalogReply {
	d, ok := store.(modelDirectory)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	f.models.cancel = cancel
	f.drawCatalog()
	p, key := *f.profile, f.secret
	ch := make(chan catalogReply, 1)
	go func() {
		defer cancel()
		ids, err := d.FetchModels(ctx, p, key)
		ch <- catalogReply{ids: ids, err: err}
	}()
	return ch
}
func (f *loginFlow) acceptCatalog(reply catalogReply) {
	m := &f.models
	m.stop()
	if reply.err != nil || len(reply.ids) == 0 {
		m.message = "一覧の取得に失敗。R 再試行　または手動で追加"
		if credential.IsCode(reply.err, "api_key_rejected") {
			m.message = "認証が拒否されました。Esc で戻り、API キーを確認してください"
			if f.back != nil && !f.newProfile {
				m.message = "認証が拒否されました。/login で API キーを確認してください"
			}
		}
		if reply.err == nil {
			m.message = "一覧が空です。前の一覧を保持しました"
		}
	} else {
		// Existing unregistered models are still available for addition, but
		// only mark IDs absent from the previous successful list as new.
		prior := make(map[string]bool, len(m.fetched))
		for _, id := range m.fetched {
			prior[id] = true
		}
		m.fresh = make(map[string]bool)
		if !f.newProfile {
			for _, id := range reply.ids {
				if !prior[id] {
					m.fresh[id] = true
				}
			}
		}
		m.fetched = slices.Clone(reply.ids)
		m.selected = slices.DeleteFunc(m.selected, func(id string) bool { return !slices.Contains(m.fetched, id) })
		m.when = time.Now()
		m.message = ""
	}
	f.drawCatalog()
}
func (f *loginFlow) drawCatalog() {
	m := &f.models
	p := &Picker{Kind: "login", Title: SafeText(f.profile.Name) + "　·　モデル一覧"}
	if m.cancel != nil {
		p.Hint = "一覧を取得中…　Esc 中止"
	} else {
		p.Hint = "Enter 追加　Space 複数選択　R 更新　Esc 戻る"
	}
	reg := f.profile.ModelIDs()
	seen := make(map[string]bool)
	for _, id := range reg {
		seen[id] = true
	}
	m.candidates = nil
	for _, id := range m.fetched {
		if seen[id] {
			continue
		}
		seen[id] = true
		m.candidates = append(m.candidates, id)
	}
	if m.message != "" && m.cancel == nil {
		p.Hint = m.message
	}
	if !m.when.IsZero() {
		note := fmt.Sprintf("最終取得 %s　未登録 %d 件", m.when.Local().Format("01/02 15:04"), len(m.candidates))
		if !f.newProfile && m.fresh != nil {
			count := 0
			for _, id := range m.candidates {
				if m.fresh[id] {
					count++
				}
			}
			note += fmt.Sprintf("　新着 %d 件", count)
		}
		p.Instructions = []string{note}
	}
	if len(m.selected) > 0 && m.cancel == nil && m.message == "" {
		p.Hint = fmt.Sprintf("Enter 選択した %d 件を登録　Space 選択・解除", len(m.selected))
	}
	for _, id := range m.candidates {
		label := "[ ] "
		if slices.Contains(m.selected, id) {
			label = "[x] "
		}
		if m.fresh[id] {
			label += "新着　"
		}
		p.Options = append(p.Options, label+SafeText(id))
	}
	p.Options = append(p.Options, "モデル ID を手動で追加", "モデル一覧を更新　R")
	for _, id := range reg {
		label := "登録済み　" + SafeText(id)
		if !m.when.IsZero() && !slices.Contains(m.fetched, id) {
			label += "　·　今回の一覧になし"
		}
		p.Options = append(p.Options, label)
	}
	if len(m.candidates) == 0 && m.when.IsZero() && m.message == "" {
		p.Selection = 1
	}
	f.picker = p
}

func (f *loginFlow) catalogKey(ctx context.Context, k Key, store ConnectionStore) (string, error) {
	m := &f.models
	if k.Paste || m.cancel != nil {
		return "", nil
	}
	i := f.picker.Selection
	n := len(m.candidates)
	if strings.EqualFold(k.Text, "r") || k.Name == "enter" && i == n+1 {
		return f.beginFetch(store)
	}
	switch k.Name {
	case "up":
		f.picker.move(-1)
	case "down", "tab":
		f.picker.move(1)
	case "pageup":
		f.picker.move(-8)
	case "pagedown":
		f.picker.move(8)
	case "home":
		f.picker.Selection = 0
	case "end":
		f.picker.Selection = len(f.picker.Options) - 1
	case "enter":
		if i == n {
			f.show(loginManual)
			return "", nil
		}
		if i > n {
			f.picker.Hint = "登録済みです。/model から使用できます"
			return "", nil
		}
		ids := m.selected
		if len(ids) == 0 {
			ids = []string{m.candidates[i]}
		}
		return f.registerModels(ctx, store, ids)
	}
	if (k.Text == " " || k.Name == "space") && i < n {
		m.message = ""
		id := m.candidates[i]
		if j := slices.Index(m.selected, id); j >= 0 {
			m.selected = slices.Delete(m.selected, j, j+1)
		} else {
			m.selected = append(m.selected, id)
		}
		f.drawCatalog()
		f.picker.Selection = i
	}
	return "", nil
}
func (f *loginFlow) registerModels(ctx context.Context, store ConnectionStore, raw []string) (string, error) {
	ids := slices.Clone(raw)
	for i := range ids {
		ids[i] = strings.TrimSpace(ids[i])
	}
	p := *f.profile
	check := p
	check.Models = slices.Concat(p.ModelIDs(), ids)
	check.AdditionalModels = nil
	if _, err := check.Selection(); err != nil {
		return "", err
	}
	if f.newProfile {
		if err := store.SaveKey(ctx, &check, f.secret); err != nil {
			return "", err
		}
		f.profile = &check
		return "saved", nil
	}
	d, ok := store.(modelDirectory)
	if !ok {
		return "", errors.New("この接続ではモデルを追加できません")
	}
	if err := d.AddModels(ctx, p, ids); err != nil {
		return "", err
	}
	f.profile.AdditionalModels = slices.Concat(p.AdditionalModels, ids)
	f.models.selected = nil
	f.models.message = fmt.Sprintf("%d 件を追加しました。使用中のモデルは維持します", len(ids))
	f.show(loginList)
	return "added", nil
}
