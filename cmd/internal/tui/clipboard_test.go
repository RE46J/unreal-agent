package tui

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

// /copy puts exactly what /export writes on the clipboard: the latest response
// body or the full conversation, independent of the TUI's display window.
func TestCopyMatchesExportAndUsesOSC52(t *testing.T) {
	text := strings.Repeat("日本語 👩🏽‍💻 line\n", 300)
	f := conversationFixture("earlier response", text)
	last, err := LastResponseText(t.Context(), f, "s", throughHistory(f))
	if err != nil || last != text {
		t.Fatal("latest response differs from the canonical body", err)
	}
	all, err := ConversationText(t.Context(), f, "s", throughHistory(f))
	if err != nil {
		t.Fatal(err)
	}
	path, err := ExportConversation(t.Context(), f, "s", throughHistory(f), filepath.Join(t.TempDir(), "exports"))
	if err != nil {
		t.Fatal(err)
	}
	// Only the export timestamp can differ between two renderings.
	stamp := regexp.MustCompile(`Exported: [^\n]*`)
	if stamp.ReplaceAllString(all, "") != stamp.ReplaceAllString(exportBody(t, path), "") {
		t.Fatal("/copy all differs from /export all")
	}
	sequence := clipboardSequence(all)
	if !strings.HasPrefix(sequence, "\x1b]52;c;") || !strings.HasSuffix(sequence, "\x07") {
		t.Fatalf("not an OSC 52 clipboard write: %q", sequence[:12])
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(strings.TrimPrefix(sequence, "\x1b]52;c;"), "\x07"))
	if err != nil || string(decoded) != all {
		t.Fatal("clipboard payload does not round-trip", err)
	}

	before := f.inspects
	source, runes, err := prepareConversationCopy(t.Context(), f, "s", throughHistory(f), false)
	if err != nil {
		t.Fatal(err)
	}
	var streamed bytes.Buffer
	writeErr := writeClipboardFrom(&streamed, source)
	closeErr := source.Close()
	if writeErr != nil || closeErr != nil {
		t.Fatalf("clipboard stream: write=%v, close=%v", writeErr, closeErr)
	}
	if f.inspects-before != 6 { // Six records, two per page, across two passes.
		t.Fatalf("wrong number of canonical pages for streaming copy: %d", f.inspects-before)
	}
	payload, ok := strings.CutPrefix(streamed.String(), "\x1b]52;c;")
	payload, ended := strings.CutSuffix(payload, "\x07")
	decoded, err = base64.StdEncoding.DecodeString(payload)
	if !ok || !ended || err != nil || streamed.String() != clipboardSequence(string(decoded)) {
		t.Fatal("streamed bytes are not the same OSC 52 encoding", err)
	}
	if stamp.ReplaceAllString(string(decoded), "") != stamp.ReplaceAllString(all, "") || utf8.RuneCount(decoded) != runes {
		t.Fatal("streamed copy differs from export bytes or rune count", runes)
	}
}

func TestWriteClipboardMatchesSequenceAcrossBufferBoundaries(t *testing.T) {
	for _, text := range []string{"", "a", "ab", "abc", strings.Repeat("日本語 👩🏽‍💻\n", 10000)} {
		var out bytes.Buffer
		if err := writeClipboard(&out, text); err != nil {
			t.Fatal(err)
		}
		if out.String() != clipboardSequence(text) {
			t.Fatal("streaming changed OSC 52 bytes")
		}
	}
}

type clipboardFailWriter struct {
	writes, failAt int
	err            error
}

func (w *clipboardFailWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == w.failAt {
		return 0, w.err
	}
	return len(p), nil
}

func TestWriteClipboardReportsOutputErrors(t *testing.T) {
	want := errors.New("clipboard output failed")
	for _, failAt := range []int{1, 2, 3} {
		out := &clipboardFailWriter{failAt: failAt, err: want}
		if err := writeClipboard(out, strings.Repeat("x", 100000)); !errors.Is(err, want) {
			t.Fatal("output error lost", err)
		}
	}
	if err := writeClipboard(&clipboardFailWriter{failAt: 1}, "small buffered payload"); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal("short flush not reported", err)
	}
}
