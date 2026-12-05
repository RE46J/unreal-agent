package host

import (
	"context"
	"errors"
	"io/fs"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// A stopped child leaves the Host so its history can be freed; a later Open
// restores it from the canonical record. Existing direct handles stay valid.
func TestStoppedChildLeavesTheHost(t *testing.T) {
	h, err := New(t.Context(), Config{Directory: t.TempDir(), Build: factory(modelFunc(func(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
		return llm.Response{Stop: llm.StopComplete}, nil
	}))})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	o := Options{ID: "child", Lifecycle: "child", Initial: []inbox.Input{input("task", "work")}}
	s, err := h.Create(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Wait(timeout(t)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err = h.Attach("child"); errors.Is(err, fs.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stopped child stayed in the Host")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if view, err := s.Inspect(0, 16); err != nil || len(view.History.Items) == 0 {
		t.Fatal("a held *Session lost its history", err)
	}
	o.Initial = nil
	again, err := h.Resume(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	if err = again.Wait(timeout(t)); err != nil {
		t.Fatal(err)
	}
	if view, err := again.Inspect(0, 16); err != nil || len(view.History.Items) == 0 {
		t.Fatal("resume did not restore the child from its record", err)
	}

	main, err := h.Create(t.Context(), Options{ID: "main", Initial: []inbox.Input{input("task", "work")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = main.Stop(timeout(t), main.Generation, inbox.StopHard, "test"); err != nil {
		t.Fatal(err)
	}
	if err = main.Wait(timeout(t)); err != nil && !errors.Is(err, context.Canceled) {
		t.Log("main stopped with", err)
	}
	if _, err = h.Attach("main"); err != nil {
		t.Fatal("stopped interactive Session no longer attachable", err)
	}
}
