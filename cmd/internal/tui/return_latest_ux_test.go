package tui

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHistoryEndReturnsToTailAndHomeReadsItAgain(t *testing.T) {
	const messages = 228
	f := lazyFixture(messages)
	keys := make(chan Key, 8)
	out := &screenObserver{}
	done := make(chan error, 1)
	theme := Theme{Plain: true}
	ctx, cancel := context.WithCancel(context.Background())
	var memory atomic.Pointer[func() MemorySnapshot]
	go func() {
		done <- Run(ctx, Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &theme,
			RegisterMemorySnapshot: func(snapshot func() MemorySnapshot) { memory.Store(&snapshot) },
		})
	}()
	t.Cleanup(func() {
		defer cancel()
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	entryCount := func() int {
		if snapshot := memory.Load(); snapshot != nil && *snapshot != nil {
			return (*snapshot)().Root.ReadEntries
		}
		return -1
	}
	waitFor(t, func() bool { return strings.Contains(out.text(), "entry-0227") && entryCount() == historyPageItems })
	keys <- Key{Name: "home"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "entry-0000") && entryCount() == messages })
	keys <- Key{Name: "end"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "entry-0227") && entryCount() == historyPageItems })
	keys <- Key{Name: "home"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "entry-0000") && entryCount() == messages })
	f.mu.Lock()
	backwards := f.backwards
	f.mu.Unlock()
	if backwards != 3 {
		t.Fatalf("want initial tail + two reads of the same older page, got %d backward reads", backwards)
	}
}

func TestHistoryEndWhileHomeIsLoading(t *testing.T) {
	f := lazyFixture(228)
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	f.gate, f.entered = gate, entered
	keys := make(chan Key, 8)
	out := &screenObserver{}
	done := make(chan error, 1)
	theme := Theme{Plain: true}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { done <- Run(ctx, Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &theme}) }()
	t.Cleanup(func() {
		defer cancel()
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	waitFor(t, func() bool { return strings.Contains(out.text(), "entry-0227") })
	keys <- Key{Name: "home"}
	waitFor(t, func() bool {
		return len(entered) == 1 && strings.Contains(out.text(), "古い履歴を読み込み中")
	})
	<-entered
	keys <- Key{Name: "end"}
	waitFor(t, func() bool {
		text := out.text()
		return strings.Contains(text, "entry-0227") && !strings.Contains(text, "古い履歴を読み込み中") && !strings.Contains(text, "scrollback:")
	})
	close(gate)
	keys <- Key{Name: "home"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "entry-0000") })
	f.mu.Lock()
	backwards := f.backwards
	f.mu.Unlock()
	if backwards != 2 {
		t.Fatalf("stale Home must not reuse or install its page, got %d successful backward reads", backwards)
	}
}
