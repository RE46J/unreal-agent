package agentrunner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
)

func writeVersionsFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "model-versions.json")
	if content != "" {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// Absent file and a file without Models are latest; "all" and "latest" pass
// through (Job 4, DESIGN section 2).
func TestModelVersionsStateMissingAndValues(t *testing.T) {
	for name, content := range map[string]string{
		"absent":         "",
		"empty models":   `{"Version":1}`,
		"latest":         `{"Version":1,"Models":"latest"}`,
		"all":            `{"Version":1,"Models":"all"}`,
		"empty models 2": `{"Version":1,"Models":""}`,
	} {
		t.Run(name, func(t *testing.T) {
			state := NewModelVersionFilter(writeVersionsFile(t, content)).State()
			want := "latest"
			if content == `{"Version":1,"Models":"all"}` {
				want = "all"
			}
			if state.Models != want || state.Problem != "" {
				t.Fatalf("state=%+v want models=%s no problem", state, want)
			}
		})
	}
}

// The four unreadable shapes all fall back to latest with a problem.
func TestModelVersionsStateUnreadableShapes(t *testing.T) {
	for name, content := range map[string]string{
		"broken JSON":     `{not json`,
		"Version 2":       `{"Version":2,"Models":"all"}`,
		"missing Version": `{"Models":"all"}`,
		"unknown member":  `{"Version":1,"Surprise":true}`,
		"Models old":      `{"Version":1,"Models":"old"}`,
	} {
		t.Run(name, func(t *testing.T) {
			state := NewModelVersionFilter(writeVersionsFile(t, content)).State()
			if state.Models != "latest" || state.Problem == "" || state.Path == "" {
				t.Fatalf("state=%+v want latest with a problem", state)
			}
		})
	}
}

// A command-written file reads back as written.
func TestModelVersionsSetRoundTrip(t *testing.T) {
	path := writeVersionsFile(t, "")
	f := NewModelVersionFilter(path)
	state, err := f.Set("all")
	if err != nil || state.Models != "all" {
		t.Fatalf("set all: %+v %v", state, err)
	}
	if got := NewModelVersionFilter(path).State(); got.Models != "all" || got.Problem != "" {
		t.Fatalf("read back=%+v", got)
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("mode=%v err=%v", info.Mode(), err)
	}
	state, err = f.Set("latest")
	if err != nil || state.Models != "latest" || NewModelVersionFilter(path).State().Models != "latest" {
		t.Fatalf("set latest: %+v %v", state, err)
	}
}

// An unreadable file is refused rather than overwritten.
func TestModelVersionsSetRefusesUnreadable(t *testing.T) {
	path := writeVersionsFile(t, `{"Version":1,"Models":"old"}`)
	f := NewModelVersionFilter(path)
	if _, err := f.Set("all"); err == nil {
		t.Fatal("set over an unreadable file succeeded")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != `{"Version":1,"Models":"old"}` {
		t.Fatalf("unreadable file changed: %q %v", data, err)
	}
}

// Apply filters by the file read now, remembers the last applied catalog,
// and never clears it on an unavailable read (Job 4, DESIGN sections 3-4).
func TestModelVersionFilterApplyAndLastCatalog(t *testing.T) {
	path := writeVersionsFile(t, "")
	f := NewModelVersionFilter(path)
	catalog := modelcatalog.Catalog{Available: true, Models: []modelcatalog.Model{{ID: "gpt-6.3-astra"}, {ID: "gpt-6.2-astra"}}}
	applied := f.Apply("openai-codex", catalog)
	if len(applied.Models) != 1 || applied.Models[0].ID != "gpt-6.3-astra" {
		t.Fatalf("latest applied=%+v", applied.Models)
	}
	last, ok := f.LastCatalog("openai-codex")
	if !ok || len(last.Models) != 1 || last.Models[0].ID != "gpt-6.3-astra" {
		t.Fatalf("last=%+v ok=%v", last, ok)
	}
	// Rewriting the file changes the next Apply without rebuilding.
	if err := os.WriteFile(path, []byte(`{"Version":1,"Models":"all"}`), 0600); err != nil {
		t.Fatal(err)
	}
	applied = f.Apply("openai-codex", catalog)
	if _, err := catalog.Find("gpt-6.2-astra"); err != nil || len(applied.Models) != 2 {
		t.Fatalf("all applied=%+v", applied.Models)
	}
	// An unavailable catalog passes through and does not clear the last one.
	unavailable := modelcatalog.Catalog{Available: false, Problem: "down", Models: []modelcatalog.Model{{ID: "gpt-6.2-astra"}}}
	if got := f.Apply("openai-codex", unavailable); got.Available || len(got.Models) != 1 {
		t.Fatalf("unavailable passed=%+v", got)
	}
	last, ok = f.LastCatalog("openai-codex")
	if !ok || len(last.Models) != 2 {
		t.Fatalf("last after unavailable=%+v ok=%v", last, ok)
	}
	if _, ok := f.LastCatalog("never-seen"); ok {
		t.Fatal("last catalog invented for an unseen route")
	}
}
