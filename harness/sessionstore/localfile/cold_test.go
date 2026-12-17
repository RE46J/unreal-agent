package localfile

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
)

func TestColdRoundTripAndGuards(t *testing.T) {
	if _, err := exec.LookPath("gpg"); err != nil {
		t.Skip("GnuPG required for encrypted round trip")
	}
	for _, compressed := range []bool{false, true} {
		label := "plain"
		if compressed {
			label = "gzip"
		}
		t.Run(label, func(t *testing.T) {
			ctx := t.Context()
			s, e, original := archiveFixture(t)
			id := e.ChildID
			base := s.archivedRecordPath(e)
			keydir := t.TempDir()
			t.Setenv("GNUPGHOME", keydir)
			mustCheckpoint(t, os.Chmod(keydir, 0700))
			key := filepath.Join(keydir, "test-key")
			mustCheckpoint(t, os.WriteFile(key, []byte("synthetic-test-only-credential\n"), 0600))
			dir := t.TempDir()
			if _, err := s.ExportCold(ctx, id, dir, key); err == nil {
				t.Fatal("live session exported")
			}
			if ok, err := s.ArchiveChild(ctx, e); err != nil || !ok {
				t.Fatal(ok, err)
			}
			if compressed {
				mustCheckpoint(t, s.CompressArchive(ctx, id))
			}
			check := func() {
				t.Helper()
				b, err := s.readRecord(id)
				if err != nil || !bytes.Equal(b, original) {
					t.Fatal("evidence changed", err)
				}
			}
			lease, err := s.AcquireWriter(id)
			mustCheckpoint(t, err)
			if _, err := s.ExportCold(ctx, id, dir, key); !errors.Is(err, ErrWriterOwned) {
				t.Fatal("busy archive", err)
			}
			lease.Close()
			recordPath, _, err := statArchive(base)
			mustCheckpoint(t, err)
			if _, err = s.ExportCold(ctx, id, dir, recordPath); err == nil {
				t.Fatal("export used the record as its own key")
			}
			ref, err := s.ExportCold(ctx, id, dir, key)
			mustCheckpoint(t, err)
			check()
			bundle := filepath.Join(dir, ref.SHA256+".zip")
			if s.ReleaseCold(ctx, id, bundle, key, true) == nil {
				t.Fatal("staged ZIP accepted as independent readback")
			}
			data, err := os.ReadFile(bundle)
			mustCheckpoint(t, err)
			if bytes.Contains(data, []byte("preserve every byte")) || bytes.Contains(data, []byte("synthetic-test-only-credential")) {
				t.Fatal("leaked evidence or key")
			}
			returned := filepath.Join(t.TempDir(), "ticket.zip")
			mustCheckpoint(t, os.WriteFile(returned, data[:len(data)-1], 0600))
			if s.ReleaseCold(ctx, id, returned, key, true) == nil {
				t.Fatal("corrupt return accepted")
			}
			mustCheckpoint(t, os.WriteFile(returned, data, 0600))
			if s.ReleaseCold(ctx, id, returned, recordPath, true) == nil {
				t.Fatal("released record used as key")
			}
			if s.ReleaseCold(ctx, id, returned, key, false) == nil {
				t.Fatal("unconfirmed return accepted")
			}
			bad := filepath.Join(keydir, "bad")
			mustCheckpoint(t, os.WriteFile(bad, []byte("wrong passphrase"), 0600))
			if s.ReleaseCold(ctx, id, returned, bad, true) == nil {
				t.Fatal("wrong key accepted")
			}
			lease, err = s.AcquireWriter(id)
			mustCheckpoint(t, err)
			if !errors.Is(s.ReleaseCold(ctx, id, returned, key, true), ErrWriterOwned) {
				t.Fatal("busy child retired")
			}
			lease.Close()
			check()
			var list []ColdCandidate
			emit := func(c ColdCandidate) error { list = append(list, c); return nil }
			mustCheckpoint(t, s.ColdCandidates(ctx, time.Now().Add(-time.Hour), e.ParentID, emit))
			if len(list) != 0 {
				t.Fatal("recent child selected")
			}
			cut := time.Now().Add(time.Second)
			s.NoteArchiveRead(id)
			mustCheckpoint(t, s.ColdCandidates(ctx, cut, e.ParentID, emit))
			if len(list) != 1 || list[0].LastOpened.IsZero() {
				t.Fatal("explicit read not indexed", list)
			}
			opened := list[0].LastOpened
			list = nil
			mustCheckpoint(t, s.ColdCandidates(ctx, opened, e.ParentID, emit))
			if len(list) != 0 {
				t.Fatal("recently read record selected", list)
			}
			mustCheckpoint(t, s.ReleaseCold(ctx, id, returned, key, true))
			if _, _, err = statArchive(base); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal("transcript not released", err)
			}
			if _, err = s.OpenRecord(id); !errors.Is(err, ErrCold) {
				t.Fatal("missing recall instruction", err)
			}
			if _, ok, err := s.ResumeArchivedUsage(e, ref.End); err != nil || !ok {
				t.Fatal("usage summary invalidated", err)
			}
			mustCheckpoint(t, s.ColdCandidates(ctx, time.Time{}, e.ParentID, emit))
			if len(list) != 1 || list[0].State != "external" || list[0].SHA256 != ref.SHA256 {
				t.Fatal(list)
			}
			if s.RecallCold(ctx, id, returned, bad) == nil {
				t.Fatal("wrong restore key accepted")
			}
			if _, err = s.OpenRecord(id); !errors.Is(err, ErrCold) {
				t.Fatal("published partial restore", err)
			}
			mustCheckpoint(t, s.RecallCold(ctx, id, dir, key))
			check()
			if !errors.Is(s.RecallCold(ctx, id, returned, key), fs.ErrExist) {
				t.Fatal("overwrote existing archive")
			}
			mustCheckpoint(t, s.AppendInput(ctx, id, inbox.Input{ID: "later", Kind: inbox.InputExternal, Payload: []byte("\"continuation\"")}))
			if s.ReleaseCold(ctx, id, returned, key, true) == nil {
				t.Fatal("stale return accepted after continuation")
			}
			b, err := s.readRecord(id)
			if err != nil || !bytes.Contains(b, []byte("continuation")) {
				t.Fatal("new work missing", err)
			}
		})
	}
}
