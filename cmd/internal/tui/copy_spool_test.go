package tui

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestConversationCopyPickerSpool(t *testing.T) {
	const user = "public user input"
	const first = "先頭 👩🏽‍💻 é\n\n改行"
	const second = "第2回答 🦉"
	for _, tc := range []struct {
		name  string
		items []int
		want  string
	}{
		{"empty", nil, ""},
		{"single_user", []int{0}, user},
		{"single_agent", []int{1, 2}, first},
		{"multiple_pages", []int{0, 1, 2, 3, 4, 5}, "## You\n\n" + user + "\n\n## Agent\n\n" + first + "\n\n## You\n\n" + user + "\n\n## Agent\n\n" + second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := conversationFixture(first, second)
			var items []host.HistoryItem
			for _, i := range tc.items {
				item := f.view.History.Items[i]
				item.Sequence = sessionstore.Sequence(len(items) + 1)
				items = append(items, item)
			}
			f.view.History.Items = items
			source, runes, err := prepareConversationCopy(t.Context(), f, "s", throughHistory(f), true)
			if tc.want == "" {
				assertCopySpoolFailure(t, source, runes, err, "no_conversation")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(source)
			closeErr := source.Close()
			if err != nil || closeErr != nil || string(got) != tc.want || runes != utf8.RuneCountInString(tc.want) {
				t.Fatalf("body=%q, runes=%d, read=%v, close=%v", got, runes, err, closeErr)
			}
			if f.inspects != (len(items)+f.pageSize-1)/f.pageSize {
				t.Fatalf("picker writes should need one forward pass: %d inspections", f.inspects)
			}
		})
	}
}

func assertCopySpoolFailure(t *testing.T, source io.ReadCloser, runes int, err error, code string) {
	t.Helper()
	if source != nil {
		_ = source.Close()
		t.Fatal("failed conversation copy returned a readable source")
	}
	var safe *ExportError
	if runes != 0 || !errors.As(err, &safe) || safe.Code != code || strings.Contains(err.Error(), "private-path") {
		t.Fatalf("failed copy returned runes=%d, err=%v; want %s", runes, err, code)
	}
}

func TestConversationCopySpoolDiscardsPartialHistory(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	for _, tc := range []struct {
		name   string
		picker bool
		failAt int
	}{
		{"picker", true, 2},
		{"markdown", false, 5}, // Three index pages, then fail on the second body page.
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := conversationFixture("first", "second")
			r := &exportFailingReader{pagedTranscriptClient: f, failAt: tc.failAt}
			source, runes, err := prepareConversationCopy(t.Context(), r, "s", throughHistory(f), tc.picker)
			assertCopySpoolFailure(t, source, runes, err, "history_unavailable")
			if r.calls != tc.failAt {
				t.Fatalf("did not reach the configured history failure: %d", r.calls)
			}
			files, err := os.ReadDir(tmp)
			if err != nil || len(files) != 0 {
				t.Fatalf("partial spool left on disk: %v, err=%v", files, err)
			}
		})
	}
}

type cancelCopyReader struct {
	Reader
	cancel context.CancelFunc
}

func (r cancelCopyReader) Inspect(ctx context.Context, id session.ID, after sessionstore.Sequence, limit int) (host.View, error) {
	v, err := r.Reader.Inspect(ctx, id, after, limit)
	if !v.History.More && err == nil {
		r.cancel() // The full prefix was returned, but the canceled copy must not be handed off.
	}
	return v, err
}

func TestConversationCopySpoolCancellationDiscardsCompletedPrefix(t *testing.T) {
	f := conversationFixture("first", "second")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	source, runes, err := prepareConversationCopy(ctx, cancelCopyReader{Reader: f, cancel: cancel}, "s", throughHistory(f), true)
	assertCopySpoolFailure(t, source, runes, err, "canceled")
}
