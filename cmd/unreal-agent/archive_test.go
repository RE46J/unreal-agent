package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

func TestArchiveCLI(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "sessions")
	s, err := localfile.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	raw := map[session.ID][]byte{}
	for _, id := range []session.ID{"live", "child-a", "child-b"} {
		if _, err = s.Create(ctx, id); err != nil {
			t.Fatal(err)
		}
		if id != "live" {
			if moved, err := s.ArchiveChild(ctx, localfile.ArchiveEntry{ChildID: id, ParentID: "live", OperationID: operation.ID(id), Status: operation.StatusCompleted}); err != nil || !moved {
				t.Fatal(moved, err)
			}
		}
		p, err := s.ResolveSessionPath(id)
		if err != nil {
			t.Fatal(err)
		}
		raw[id], err = os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
	}
	cli := func(mode, expect string, fail bool) {
		t.Helper()
		var out bytes.Buffer
		err := runExecutableWithStreams(ctx, "unreal-agent", []string{"archive", mode, "--sessions", dir, "--mib-per-sec", "16"}, &out, io.Discard)
		if (err != nil) != fail || !strings.Contains(out.String(), expect) {
			t.Fatalf("%s: %q, %v", mode, out.String(), err)
		}
	}
	lock, err := s.AcquireWriter("child-b")
	if err != nil {
		t.Fatal(err)
	}
	cli("compress", "changed=1 unchanged=0 busy=1 failed=0", false)
	if err = lock.Close(); err != nil {
		t.Fatal(err)
	}
	cli("compress", "changed=1 unchanged=1 busy=0 failed=0", false)
	cli("compress", "changed=0 unchanged=2 busy=0 failed=0", false)
	p, err := s.ResolveSessionPath("child-a")
	if err != nil {
		t.Fatal(err)
	}
	valid, err := os.ReadFile(p + ".gz")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Truncate(p+".gz", int64(len(valid)-3)); err != nil {
		t.Fatal(err)
	}
	cli("restore", "changed=1 unchanged=0 busy=0 failed=1", true)
	if _, err = os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("corrupt restore published", err)
	}
	if err = os.WriteFile(p+".gz", valid, 0600); err != nil {
		t.Fatal(err)
	}
	cli("restore", "changed=1 unchanged=1 busy=0 failed=0", false)
	cli("restore", "changed=0 unchanged=2 busy=0 failed=0", false)
	for id, want := range raw {
		p, err := s.ResolveSessionPath(id)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		if err != nil || !bytes.Equal(b, want) {
			t.Fatal("round trip", id, err)
		}
	}
	for _, args := range [][]string{{"compress"}, {"compress", "--sessions", dir, "--mib-per-sec", "-1"}, {"delete", "--sessions", dir}} {
		if err = runArchive(ctx, args, io.Discard); err == nil {
			t.Fatal("invalid arguments accepted", args)
		}
	}
}
