package main

import (
	"bytes"
	"encoding/json"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"io"
	"path/filepath"
	"testing"
)

func TestArchiveListOnlyPublishedAndExplicitRelease(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "sessions")
	s, err := localfile.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Create(ctx, "active"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Create(ctx, "settled"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ArchiveChild(ctx, localfile.ArchiveEntry{ChildID: "settled", ParentID: "active", OperationID: "start", Status: operation.StatusCompleted}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	var out bytes.Buffer
	if err = runArchive(ctx, []string{"list", "--sessions", dir, "--parent", "active"}, &out); err != nil {
		t.Fatal(err)
	}
	var c localfile.ColdCandidate
	if err = json.Unmarshal(out.Bytes(), &c); err != nil || c.Child != "settled" || c.State != "local" || c.Size <= 0 {
		t.Fatal(c, err)
	}
	for _, args := range [][]string{{"list", "--older-than", "-1h"}, {"release", "--child", "settled", "--key-file", "key", "--returned", "local.zip"}, {"release", "--child", "settled", "--key-file", "key", "--cloud-verified"}, {"export", "--child", "active"}, {"recall", "--child", "settled", "--key-file", "key"}} {
		if err = runArchive(ctx, append(args, "--sessions", dir), io.Discard); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if _, err = s.StatSession("settled"); err != nil {
		t.Fatal(err)
	}
}
