package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"net"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/chatapi"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/openai"
)

// Compatible is public, explicit subscription-independent configuration. A
// credential is bound to a digest of this configuration, including the origin.
// Neither the display name nor a model alias can redirect an existing key.
type Compatible struct {
	Name, BaseURL, Protocol string
	Models                  []string
	// AdditionalModels contains explicit additions from local storage. It
	// never changes the initial profile digest or a saved runtime binding.
	AdditionalModels []string `json:"-"`
}

func (p Compatible) ModelIDs() []string {
	return slices.Concat(p.Models, p.AdditionalModels)
}

const (
	Responses       = "responses"
	ChatCompletions = "chat/completions"
)

func IsCompatible(id string) bool {
	return strings.HasPrefix(id, "compat-") && len(id) == len("compat-")+32
}

func (p Compatible) Selection() (Selection, error) {
	invalid := Selection{}
	if strings.TrimSpace(p.Name) == "" || strings.IndexFunc(p.Name, unicode.IsControl) >= 0 || len(p.Name) > 128 {
		return invalid, errors.New("接続名を確認してください")
	}
	if p.Protocol != Responses && p.Protocol != ChatCompletions {
		return invalid, errors.New("API 形式を選択してください")
	}
	u, err := url.Parse(p.BaseURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(p.BaseURL, "#") || strings.TrimRight(p.BaseURL, "/") != p.BaseURL ||
		u.Scheme != "https" && !(u.Scheme == "http" && (strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback())) {
		return invalid, errors.New("ベース URL を確認してください（HTTPS またはローカル HTTP、認証情報・クエリなし）")
	}
	if strings.HasSuffix(u.Path, "/responses") || strings.HasSuffix(u.Path, "/chat/completions") {
		return invalid, errors.New("URL の末尾に /responses や /chat/completions を含めずに入力してください")
	}
	if err := ValidateCompatibleModels(p.Models); err != nil {
		return invalid, err
	}
	raw, err := json.Marshal(p)
	if err != nil || len(raw) > 64<<10 {
		return invalid, errors.New("接続情報を保存できません")
	}
	sum := sha256.Sum256(raw)
	id := "compat-" + hex.EncodeToString(sum[:16])
	return Selection{Version: 1, Provider: id, Model: Model{ID: p.Models[0]}, Endpoint: p.BaseURL, Auth: credential.Reference{Provider: id, ID: "primary", Method: credential.APIKey}, MaxAttempts: 2, Source: string(raw)}, nil
}

// ValidateCompatibleModels checks the same IDs for profiles and local additions.
func ValidateCompatibleModels(ids []string) error {
	if len(ids) == 0 {
		return errors.New("モデル ID を指定してください")
	}
	seen := make(map[string]bool, len(ids))
	for _, m := range ids {
		if m == "" || len(m) > 128 || strings.IndexFunc(m, unicode.IsControl) >= 0 || strings.IndexFunc(m, unicode.IsSpace) >= 0 || seen[m] {
			return errors.New("モデル ID が空、不正、または重複しています")
		}
		seen[m] = true
	}
	return nil
}

// CompatibleModels reads only locally approved additions for an immutable
// connection ID, never the (untrusted) results of a provider listing.
type CompatibleModels func(id string) []string

// CompatibleProfile revalidates the public binding on resume and in a child
// process, including a session whose model changed within the same catalog.
func CompatibleProfile(s Selection) (Compatible, bool) {
	return CompatibleModels(nil).Profile(s)
}

func (models CompatibleModels) Profile(s Selection) (Compatible, bool) {
	var p Compatible
	if !IsCompatible(s.Provider) || json.Unmarshal([]byte(s.Source), &p, json.RejectUnknownMembers(true)) != nil {
		return p, false
	}
	canonical, err := p.Selection()
	if err != nil || canonical.Provider != s.Provider || canonical.Endpoint != s.Endpoint || canonical.Auth != s.Auth {
		return Compatible{}, false
	}
	if models != nil {
		p.AdditionalModels = models(canonical.Provider)
	}
	return p, slices.Contains(p.Models, s.Model.ID) || slices.Contains(p.AdditionalModels, s.Model.ID)
}

// descriptor leaves the static registry immutable across /model refresh.
// A saved binding must resolve to the exact endpoint-specific credential.
func (r *Registry) descriptor(s Selection) (Descriptor, bool) {
	if d, ok := r.entries[s.Provider]; ok {
		return d, true
	}
	p, ok := r.CompatibleModels().Profile(s)
	if !ok || !r.compatible {
		return Descriptor{}, false
	}
	d := Descriptor{ID: s.Provider, Endpoint: p.BaseURL, Capabilities: []string{"tools"}, AuthMethods: []credential.Method{credential.APIKey}, CatalogModels: true, FullToolBatch: p.Protocol == ChatCompletions}
	for _, id := range p.ModelIDs() {
		d.Models = append(d.Models, Model{ID: id})
	}
	d.New = func(c BuildConfig, m credential.Material) (Client, error) {
		if p.Protocol == ChatCompletions {
			return chatapi.New(c.HTTPClient, c.Selection.Endpoint, m.Token, c.Selection.MaxAttempts), nil
		}
		return openai.NewClient(openai.Config{APIKey: m.Token.Reveal(), BaseURL: c.Selection.Endpoint, MaxAttempts: &c.Selection.MaxAttempts, HTTPClient: c.HTTPClient})
	}
	return d, true
}

// WithCompatibleProfiles opts a Host registry into explicit API profiles.
func (r *Registry) WithCompatibleProfiles() *Registry {
	return r.WithCompatibleModels(nil)
}

func (r *Registry) WithCompatibleModels(models CompatibleModels) *Registry {
	return &Registry{entries: r.entries, compatible: true, additions: models}
}

func (r *Registry) CompatibleModels() CompatibleModels {
	if r == nil {
		return nil
	}
	return r.additions
}
