package tui

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func TestResumedCanonicalConversationExportAndCopy(t *testing.T) {
	// 270 canonical items span three TUI pages; most precede the Host's
	// 128-item resident tail. Build the expected text from the fixture inputs,
	// not a second read via Host that could omit the same older records.
	const turns = 90
	var markdown, pickerText strings.Builder
	markdown.WriteString("# Unreal Agent Session Export\n\nSession: copy-bench\nExported: <clock>\n" +
		"Latest cache -; Session cache -\nAverage input tokens / call  unknown\n" +
		"Pruned tool results  0 · estimated tokens removed 0 · epochs 0\n")
	client, through, _ := copySessionFixture(t, func(add func(sessionstore.ItemKind, any)) {
		var previous session.TurnID
		for i := 1; i <= turns; i++ {
			user := fmt.Sprintf("Question %03d 日本語\nsecond line", i)
			agent := fmt.Sprintf("Answer %03d 👩🏽‍💻\n\n**original Markdown**", i)
			payload, err := json.Marshal(user)
			if err != nil {
				t.Fatal(err)
			}
			turn := session.TurnID(fmt.Sprintf("turn-%03d", i))
			add(sessionstore.ItemInput, inbox.Input{ID: inbox.ID(fmt.Sprintf("input-%03d", i)), Kind: inbox.InputExternal, Payload: payload})
			add(sessionstore.ItemTurn, session.Turn{ID: turn, PreviousTurnID: previous, Type: session.TurnRegular})
			add(sessionstore.ItemModelResponse, sessionstore.ModelResponse{TurnID: turn, Response: llm.Response{
				Model: "fixture-model", Stop: llm.StopComplete, Output: []llm.Item{
					{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Phase: "analysis", Text: "not a public answer"}},
					{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Phase: "final", Text: agent}},
				},
			}})
			previous = turn

			fmt.Fprintf(&markdown, "\n## Turn %d\n\nTimestamp: 2023-11-14T22:13:20Z\n\n### You\n\n%s\n\n### Agent\n\nObserved model: fixture-model\n\n%s\n", i, user, agent)
			if i > 1 {
				pickerText.WriteString("\n\n")
			}
			fmt.Fprintf(&pickerText, "## You\n\n%s\n\n## Agent\n\n%s", user, agent)
		}
	})
	ctx, id := t.Context(), client.owner.ID
	assertBody := func(t *testing.T, got, want string, withClock bool) {
		t.Helper()
		if withClock {
			// Only the wall-clock export timestamp is generated at read time.
			lines := strings.SplitN(got, "\n", 6)
			if len(lines) != 6 || !strings.HasPrefix(lines[3], "Exported: ") || lines[3] == "Exported: " {
				t.Fatal("missing export timestamp header")
			}
			lines[3] = "Exported: <clock>"
			got = strings.Join(lines, "\n")
		}
		if got != want {
			i := 0
			for i < min(len(got), len(want)) && got[i] == want[i] {
				i++
			}
			t.Fatalf("transcript differs at byte %d: got %q (%d total bytes), want %q (%d total bytes)",
				i, got[i:min(i+80, len(got))], len(got), want[i:min(i+80, len(want))], len(want))
		}
	}

	t.Run("export", func(t *testing.T) {
		path, err := ExportConversation(ctx, client, id, through, filepath.Join(t.TempDir(), "exports"))
		if err != nil {
			t.Fatal(err)
		}
		assertBody(t, exportBody(t, path), markdown.String(), true)
	})
	for _, tc := range []struct {
		name   string
		picker bool
		want   string
	}{
		{"copy_all", false, markdown.String()},
		{"picker_all", true, pickerText.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			boundary := through
			if tc.picker {
				p, err := loadCopyPicker(ctx, client, id, through) // Real Host InspectBefore.
				if err != nil {
					t.Fatal(err)
				}
				if !p.copyAll() || !p.CopyOlder || p.CopyBefore != through-historyPageItems+1 {
					t.Fatalf("picker must offer all while older pages are omitted: before=%d, older=%v", p.CopyBefore, p.CopyOlder)
				}
				boundary = p.CopyThrough
			}
			source, runes, err := prepareConversationCopy(ctx, client, id, boundary, tc.picker)
			if err != nil {
				t.Fatal(err)
			}
			var terminal bytes.Buffer
			writeErr := writeClipboardFrom(&terminal, source)
			closeErr := source.Close()
			if writeErr != nil || closeErr != nil {
				t.Fatalf("clipboard stream: write=%v, close=%v", writeErr, closeErr)
			}
			payload, started := strings.CutPrefix(terminal.String(), "\x1b]52;c;")
			payload, ended := strings.CutSuffix(payload, "\x07")
			body, err := base64.StdEncoding.DecodeString(payload)
			if !started || !ended || err != nil || utf8.RuneCount(body) != runes {
				t.Fatalf("invalid OSC 52 payload: started=%v, ended=%v, runes=%d, err=%v", started, ended, runes, err)
			}
			assertBody(t, string(body), tc.want, !tc.picker)
		})
	}
	t.Logf("compared all %d turns (%d canonical items) in Markdown export and both OSC 52 copy modes", turns, through)
}
