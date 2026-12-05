package tui

import (
	"context"
	"encoding/base64"
	"regexp"
	"strings"
	"testing"
)

func TestRunCopyAllWritesCanonicalConversationToClipboard(t *testing.T) {
	f := conversationFixture("先の返答", "最後の返答 👩🏽‍💻")
	want, err := ConversationText(t.Context(), f, "s", throughHistory(f))
	if err != nil {
		t.Fatal(err)
	}
	keys := make(chan Key, 4)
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
	waitFor(t, func() bool { return strings.Contains(out.text(), "最後の返答") })
	keys <- Key{Text: "/copy all"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "文字コピーしました") })
	const osc = "\x1b]52;c;"
	_, after, found := strings.Cut(out.rawText(), osc)
	encoded, _, complete := strings.Cut(after, "\x07")
	if !found || !complete {
		t.Fatal("missing complete OSC 52 clipboard write")
	}
	body, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	stamp := regexp.MustCompile(`Exported: [^\n]*`)
	if stamp.ReplaceAllString(string(body), "") != stamp.ReplaceAllString(want, "") {
		t.Fatalf("/copy all did not write the canonical Markdown: %q", body)
	}
}
