//go:build linux || darwin

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/provider"
)

func TestCompatibleFetchCacheAndExplicitAdd(t *testing.T) {
	ctx := t.Context()
	var status atomic.Int32
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/team/v1/models" || r.Header.Get("Authorization") != "Bearer dummy-only-key" {
			t.Error("unexpected request")
			w.WriteHeader(500)
			return
		}
		switch code := int(status.Load()); code {
		case 0:
			io.WriteString(w, `{"data":[{"id":"zeta"},{"id":"a-new"},{"id":"a-new"},{"id":"bad id"},{"id":"dummy-only-key"},{"id":"fetched"}]}`)
		case 200:
			io.WriteString(w, `{"data":[]}`)
		case 302:
			http.Redirect(w, r, "/other", 302)
		default:
			http.Error(w, "provider-body-private", code)
		}
	}))
	defer server.Close()
	d := connectionDirectory(filepath.Join(t.TempDir(), "connections"))
	p := provider.Compatible{Name: "Example", BaseURL: server.URL + "/team/v1", Protocol: provider.ChatCompletions}
	key := credential.NewSecret("dummy-only-key")
	want := []string{"a-new", "fetched", "zeta"}
	got, err := d.FetchModels(ctx, p, key)
	if err != nil || !slices.Equal(got, want) {
		t.Fatal("registration fetch", err)
	}
	if _, err := os.Stat(string(d)); !os.IsNotExist(err) {
		t.Fatal("new registration persisted prematurely")
	}
	p.Models = []string{"zeta", "original"}
	if err := d.SaveKey(ctx, &p, key); err != nil {
		t.Fatal(err)
	}
	orig, _ := p.Selection()
	got, err = d.FetchModels(ctx, p, credential.Secret{})
	if err != nil || !slices.Equal(got, want) {
		t.Fatal("saved fetch", err)
	}
	cached, when := d.CachedModels(p)
	if !slices.Equal(cached, want) || when.IsZero() {
		t.Fatal("missing cache")
	}
	for _, code := range []int32{302, 401, 403, 404, 429, 500, 200} {
		status.Store(code)
		if _, err := d.FetchModels(ctx, p, credential.Secret{}); err == nil || strings.Contains(err.Error(), "private") || credential.IsCode(err, "api_key_rejected") != (code == 401 || code == 403) {
			t.Fatal(code, err)
		}
		if ids, at := d.CachedModels(p); !slices.Equal(ids, cached) || !at.Equal(when) {
			t.Fatal(code, "cache lost")
		}
	}
	forged := p
	forged.BaseURL = server.URL + "/other"
	if _, err := d.FetchModels(ctx, forged, credential.Secret{}); err == nil {
		t.Fatal("retargeted stored key")
	}
	if calls.Load() != 9 {
		t.Fatal("unexpected network access", calls.Load())
	}
	reg, err := registeredProviders(agentrunner.RuntimeIdentity{Provider: orig}, nil)
	if err != nil {
		t.Fatal(err)
	}
	reg = reg.WithCompatibleModels(d.additionalModels)
	selection := orig
	selection.Model.ID = "a-new"
	if _, err := reg.WithModel(selection); err == nil {
		t.Fatal("listing allowed inference before explicit addition")
	}
	if err := d.AddModels(ctx, p, []string{"a-new", "zeta", "manual"}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.WithModel(selection); err != nil {
		t.Fatal("added model unavailable", err)
	}
	selection.Model.ID = "fetched"
	if _, err := reg.WithModel(selection); err == nil {
		t.Fatal("unselected model accepted")
	}
	saved, err := d.Profiles()
	if err != nil || len(saved) != 1 || !slices.Equal(saved[0].ModelIDs(), []string{"zeta", "original", "a-new", "manual"}) {
		t.Fatal("profile", err)
	}
	next, err := saved[0].Selection()
	if err != nil || next.Provider != orig.Provider || next.Source != orig.Source || next.Auth != orig.Auth || next.Model.ID != orig.Model.ID {
		t.Fatal("changed original binding")
	}
	if err := d.AddModels(ctx, p, []string{"bad id"}); err == nil {
		t.Fatal("bad ID accepted")
	}
	if err := d.SaveKey(ctx, &saved[0], credential.NewSecret("replacement-key")); err != nil {
		t.Fatal(err)
	}
	if ids, at := d.CachedModels(p); len(ids) != 0 || !at.IsZero() {
		t.Fatal("key rotation carried the previous account listing forward")
	}
	if !slices.Equal(d.additionalModels(next.Provider), []string{"a-new", "manual"}) {
		t.Fatal("key rotation lost explicit additions")
	}
	if calls.Load() != 9 {
		t.Fatal("unexpected inference")
	}
}

func TestCompatibleConcurrentAdditions(t *testing.T) {
	d := connectionDirectory(filepath.Join(t.TempDir(), "connections"))
	p := provider.Compatible{Name: "Example", BaseURL: "https://example.invalid/v1", Protocol: provider.Responses, Models: []string{"default"}}
	if err := d.SaveKey(t.Context(), &p, credential.NewSecret("dummy-key")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, id := range []string{"one", "two", "three", "one"} {
		wg.Go(func() {
			if err := d.AddModels(t.Context(), p, []string{id}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	s, _ := p.Selection()
	got := d.additionalModels(s.Provider)
	slices.Sort(got)
	if !slices.Equal(got, []string{"one", "three", "two"}) {
		t.Fatal(got)
	}
	if err := os.WriteFile(filepath.Join(string(d), s.Provider+additionsFile), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.AddModels(t.Context(), p, []string{"four"}); err == nil {
		t.Fatal("corrupt file overwritten")
	}
	profiles, err := d.Profiles()
	if err != nil || len(profiles) != 1 || !slices.Equal(profiles[0].ModelIDs(), p.Models) {
		t.Fatal("damaged additions affected the original binding")
	}
}
