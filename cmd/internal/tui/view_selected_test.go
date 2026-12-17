package tui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
)

func TestViewChangesSerializeAndKeepFinalChoice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var writes []string
		out, key := commandSession(t, Config{Client: newFake(), InitialView: ViewChat, SaveView: func(_ context.Context, v string) error {
			writes = append(writes, v)
			if len(writes) == 1 {
				<-release
				return nil
			}
			return errors.New("write failed")
		}})
		for _, cmd := range []string{"/view orchestration", "/view chat", "/view split"} {
			key(Key{Text: cmd}, Key{Name: "enter"})
		}
		if len(writes) != 1 {
			t.Fatalf("concurrent save %v", writes)
		}
		close(release)
		synctest.Wait()
		if strings.Join(writes, ",") != "orchestration,split" || !strings.Contains(out.text(), "保存できません") {
			t.Errorf("writes=%q %s", writes, out.text())
		}
	})
}

// The terminal starts in the saved view and reports only the views the person
// chooses, never the Chat fallback it reports to the observer on exit.
func TestViewSelectionStartsSavedAndReportsChoices(t *testing.T) {
	f := conversationFixture("SAVED VIEW RESPONSE")
	var mu sync.Mutex
	var chosen []ViewMode
	keys, out, done := make(chan Key, 32), &screenObserver{}, make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		done <- Run(ctx, Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &Theme{Plain: true}, Size: func() (int, int) { return 160, 40 },
			InitialView: ViewChat,
			SaveView: func(_ context.Context, v string) error {
				mu.Lock()
				defer mu.Unlock()
				chosen = append(chosen, ViewMode(v))
				return nil
			},
		})
	}()
	waitFor(t, func() bool { return strings.Contains(out.text(), "SAVED VIEW RESPONSE") })
	viewCommand(keys, "/view orchestration")
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(chosen) == 1
	})
	keys <- Key{Name: "detach"}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(chosen) != 1 || chosen[0] != ViewOrchestration {
		t.Fatalf("reported views = %v; want only the chosen orchestration view", chosen)
	}
}
