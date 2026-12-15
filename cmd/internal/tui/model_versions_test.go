package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// /model versions shows the current value and file; latest/all switch it;
// an unreadable file is refused with its problem shown (Job 4, DESIGN
// section 2). The Host callback stands in for the real wiring.
func TestModelVersionsCommand(t *testing.T) {
	t.Setenv("LC_ALL", "C.UTF-8")
	f := newFake()
	f.view.Session.Session = session.Session{ID: "s", CreatedAt: time.Now()}
	f.view.History.Items = []host.HistoryItem{{Sequence: 1, Kind: sessionstore.ItemHostRecord, Data: sessionstore.HostRecord{Version: 1, Kind: "configuration", Configuration: []byte(`{"Provider":{"provider":"openai-codex","model":{"id":"m0"}},"ReasoningEffort":"medium","SystemPrompt":"prompt-sensitive"}`)}}}
	keys := make(chan Key, 128)
	out := &screenObserver{}
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	theme := Theme{Plain: true}
	state := "latest"
	calls := make(chan string, 8)
	go func() {
		done <- Run(ctx, Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &theme, Size: func() (int, int) { return 80, 24 },
			ModelVersions: func(_ context.Context, want string) (string, string, string, error) {
				calls <- want
				if state == "broken" {
					// checked below
				} else if want != "" {
					state = want
				}
				if state == "broken" {
					return "latest", "/state/model-versions.json", "Models \"old\" is not \"latest\" or \"all\"", errors.New("model-versions.json が読めないので上書きしません")
				}
				return state, "/state/model-versions.json", "", nil
			}})
	}()
	t.Cleanup(func() {
		defer cancel()
		keys <- Key{Name: "detach"}
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			cancel()
			t.Error("TUI did not detach")
		}
	})
	waitFor(t, func() bool { return strings.Contains(out.text(), "入力待ち") })
	command := func(text string) { t.Helper(); keys <- Key{Text: text}; keys <- Key{Name: "enter"} }
	nextCall := func(want string) {
		t.Helper()
		select {
		case got := <-calls:
			if got != want {
				t.Fatalf("ModelVersions want=%q got=%q", want, got)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("ModelVersions(%q) never called", want)
		}
	}
	shown := func(want string) bool {
		return strings.Contains(out.text(), "model versions: "+want) && !strings.Contains(out.text(), "⠠ model versions")
	}
	// Each command runs while the previous notice is gone (Busy cleared),
	// so wait for the prompt to be free before typing the next one.
	idle := func() bool {
		return strings.Contains(out.text(), "入力待ち") && !strings.Contains(out.text(), "⠠ model versions")
	}
	command("/model versions")
	nextCall("")
	waitFor(t, func() bool { return shown("latest") })
	waitFor(t, idle)
	command("/model versions all")
	nextCall("all")
	waitFor(t, func() bool { return shown("all") })
	waitFor(t, idle)
	command("/model versions latest")
	nextCall("latest")
	waitFor(t, func() bool { return shown("latest") })
	waitFor(t, idle)
	// An unreadable file: the Host refuses the write; the problem is shown.
	state = "broken"
	command("/model versions all")
	nextCall("all")
	waitFor(t, func() bool { return strings.Contains(out.text(), "上書きしません") })
}

// The catalog lists the versions commands (the menu shows /model only;
// its choices appear after choosing it, like /view split).
func TestModelVersionsMenuEntries(t *testing.T) {
	for _, want := range []string{"/model versions latest", "/model versions all"} {
		found := false
		for _, c := range commandCatalog {
			if c.Name == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("menu is missing %q", want)
		}
	}
}
