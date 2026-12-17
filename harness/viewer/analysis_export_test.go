package viewer

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestAnalysisRowsFitExtensionRequest(t *testing.T) {
	const root = "01234567-89ab-cdef-0123-456789abcdef"
	now := time.Date(2099, time.September, 9, 9, 9, 9, 123456789, time.FixedZone("UTC-7", -7*60*60))
	rows := make([]Row, 1090)
	rows[0] = Row{ID: root, Runtime: RuntimeRunning, LastActivityAt: now}
	for i := 1; i < len(rows); i++ {
		rows[i] = Row{ID: subagent.ChildID(root, operation.ID(fmt.Sprint(i))), Runtime: RuntimeRunning, LastActivityAt: now}
	}
	remote := Remote{ParentID: root}
	for _, action := range []string{"analyze_tree", "analyze_export"} {
		q := remote.analysisRequest(action, now, rows)
		if action == "analyze_tree" {
			q.AnalysisView = AnalysisView{View: "Agents"}
		}
		raw, err := json.Marshal(q)
		must(t, err)
		if len(raw) > maxExtensionRequest {
			t.Fatalf("%s request: %d rows encoded to %d bytes, cap %d", action, len(rows), len(raw), maxExtensionRequest)
		}
		t.Logf("%s request: %d rows, %d bytes, cap %d", action, len(rows), len(raw), maxExtensionRequest)
	}
}

func TestAnalysisReportsOverPrivateSocket(t *testing.T) {
	dir := t.TempDir()
	must(t, os.Chmod(dir, 0700))
	h := viewerOwner(t, dir)
	ctx := t.Context()
	parent, err := h.Create(ctx, host.Options{ID: "parent", Lifecycle: "interactive", Policy: permission.Unrestricted()})
	must(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	projected := Row{ID: "child", Runtime: RuntimeUnknown, LastActivityAt: now.Add(-time.Second)}
	rows := []Row{projected}
	rows[0].ParentID = parent.ID // Unused by the callback; do not put it on the wire.
	small := jsontext.Value(`{"Report":"small"}`)
	// Force a byte split inside a multi-byte rune in otherwise valid JSON.
	prefix := []byte(`{"Report": "`)
	large := append(make(jsontext.Value, 0, maxExtensionReply+128), prefix...)
	large = append(large, bytes.Repeat([]byte{'a'}, analysisChunkSize-len(prefix)-1)...)
	large = append(large, "空"...)
	large = append(large, bytes.Repeat([]byte{'b'}, maxExtensionReply-len(large)+128-2)...)
	large = append(large, '"', '}')
	type readInput struct {
		action string
		owner  *host.Session
		now    time.Time
		rows   []Row
		view   AnalysisView
	}
	seen := make(chan readInput, 4)
	serve := func(action string) func(context.Context, *host.Session, time.Time, []Row, AnalysisView) (jsontext.Value, error) {
		var calls atomic.Int32
		return func(_ context.Context, owner *host.Session, at time.Time, live []Row, view AnalysisView) (jsontext.Value, error) {
			select {
			case seen <- readInput{action: action, owner: owner, now: at, rows: live, view: view}:
			default:
				return nil, errors.New("unexpected extra analysis request")
			}
			if calls.Add(1) == 1 {
				return small, nil
			}
			return large, nil
		}
	}
	export := serve("analyze_export")
	handler := ExtensionHandler{Host: h, AnalysisRead: serve("analyze_tree"), AnalysisExport: func(ctx context.Context, owner *host.Session, now time.Time, rows []Row) (jsontext.Value, error) {
		return export(ctx, owner, now, rows, AnalysisView{})
	}}
	socket := filepath.Join(dir, "host.sock")
	server, err := gateway.StartSessionCommands(ctx, socket, gateway.Config{Host: h, Extension: handler})
	must(t, err)
	t.Cleanup(func() { must(t, server.Close()) })
	client := gateway.NewClient(socket)
	t.Cleanup(func() { must(t, client.Close()) })
	for _, route := range []struct {
		action string
		read   func(Remote, context.Context, time.Time, []Row) (jsontext.Value, error)
		view   AnalysisView
	}{{"analyze_tree", func(r Remote, ctx context.Context, now time.Time, rows []Row) (jsontext.Value, error) {
		return r.ReadAnalysis(ctx, now, rows, AnalysisView{View: "Agents"})
	}, AnalysisView{View: "Agents"}}, {"analyze_export", Remote.ReadAnalysisExport, AnalysisView{}}} {
		t.Run(route.action, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				report jsontext.Value
				frames int
			}{{"single", small, 1}, {"split", large, 2}} {
				t.Run(tc.name, func(t *testing.T) {
					var lengths []int
					remote := Remote{ParentID: parent.ID, CallPages: func(ctx context.Context, q jsontext.Value, consume func(jsontext.Value) error) error {
						return client.ExtensionPages(ctx, q, func(frame jsontext.Value) error {
							lengths = append(lengths, len(frame))
							if tc.frames == 1 && string(frame) != `{"Analysis":{"Report":"small"}}` {
								return fmt.Errorf("single reply changed (got %d bytes)", len(frame))
							}
							return consume(frame)
						})
					}}
					got, err := route.read(remote, ctx, now, rows)
					must(t, err)
					if !bytes.Equal(got, tc.report) {
						t.Fatalf("report differs: got %d bytes, want %d", len(got), len(tc.report))
					}
					if len(lengths) != tc.frames {
						t.Fatalf("frame lengths %v, want %d frames", lengths, tc.frames)
					}
					for _, size := range lengths {
						if size > maxExtensionReply {
							t.Fatalf("frame size %d exceeds %d", size, maxExtensionReply)
						}
					}
					select {
					case input := <-seen:
						if input.action != route.action || input.owner != parent || !input.now.Equal(now) || (!reflect.DeepEqual(input.rows, []Row{projected}) || input.view != route.view) {
							t.Fatalf("wrong input: action=%s owner=%v time=%v rows=%+v", input.action, input.owner.ID, input.now, input.rows)
						}
					default:
						t.Fatal("missing analysis callback")
					}
					if len(seen) != 0 {
						t.Fatal("extra analysis callback while reading one report")
					}
					t.Logf("report bytes=%d, frame bytes=%v, callbacks=1", len(got), lengths)
				})
			}
			t.Run("missing_owner", func(t *testing.T) {
				remote := Remote{ParentID: "missing-owner", CallPages: client.ExtensionPages}
				got, err := route.read(remote, ctx, now, rows)
				if !errors.Is(err, fs.ErrNotExist) || got != nil || len(seen) != 0 {
					t.Fatalf("owner validation: reply bytes=%d, err=%v, callbacks=%d", len(got), err, len(seen))
				}
			})
		})
	}
}

func TestAnalysisReplyErrors(t *testing.T) {
	const complete = `{"AnalysisChunk":"e30=","AnalysisFinal":true}`
	interrupted := errors.New("transport interrupted")
	for _, tc := range []struct {
		name   string
		frames []string
		err    error
		code   string
	}{
		{name: "unsupported action", frames: []string{`{"Error":"unsupported_action"}`}, code: "unsupported_action"},
		{name: "empty", code: "invalid_reply"},
		{name: "missing final even with valid assembled JSON", frames: []string{`{"AnalysisChunk":"e30="}`}, code: "invalid_reply"},
		{name: "final with invalid JSON", frames: []string{`{"AnalysisChunk":"ew==","AnalysisFinal":true}`}, code: "invalid_reply"},
		{name: "truncated final frame", frames: []string{`{"AnalysisChunk":"ew=="}`, `{"AnalysisChunk":"fQ==","AnalysisFinal":tru`}, code: "invalid_reply"},
		{name: "truncated HTTP after final frame", frames: []string{complete}, err: interrupted},
		{name: "extra after final", frames: []string{complete, complete}, code: "invalid_reply"},
		{name: "mixed reply", frames: []string{`{"AnalysisChunk":"ew=="}`, `{"Analysis":{}}`}, code: "invalid_reply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := Remote{CallPages: func(_ context.Context, _ jsontext.Value, consume func(jsontext.Value) error) error {
				for _, frame := range tc.frames {
					if err := consume(jsontext.Value(frame)); err != nil {
						return err
					}
				}
				return tc.err
			}}
			got, err := remote.ReadAnalysis(t.Context(), time.Time{}, nil, AnalysisView{View: "Time", Raw: true})
			var ext *ExtensionError
			if got != nil || (tc.code != "" && (!errors.As(err, &ext) || ext.Code != tc.code)) || (tc.err != nil && !errors.Is(err, tc.err)) {
				t.Fatalf("reply bytes=%d, err=%v, want error %s%v", len(got), err, tc.code, tc.err)
			}
		})
	}
}

func TestAnalysisSnapshotFallsBackToSingleSheet(t *testing.T) {
	for _, tc := range []struct {
		name    string
		n       int
		oldHost bool
	}{{"legacy", 1, true}, {"large", 3000, false}} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			remote := Remote{ParentID: "test", CallPages: func(_ context.Context, b jsontext.Value, consume func(jsontext.Value) error) error {
				var q extensionRequest
				must(t, json.Unmarshal(b, &q))
				calls++
				if len(b) > maxExtensionRequest {
					t.Fatal("oversized request")
				}
				if tc.oldHost && calls == 1 {
					if !q.Snapshot || len(q.Rows) != 1 {
						t.Fatal("missing hints")
					}
					return consume(jsontext.Value(`{"Error":"invalid_request"}`))
				}
				if q.View != "Tools" || q.Snapshot || len(q.Rows) != 0 {
					t.Fatal("not a single-sheet retry")
				}
				return consume(jsontext.Value(`{"Analysis":{"Report":"ok"}}`))
			}}
			rows := make([]Row, tc.n)
			for i := range rows {
				rows[i].ID = "01234567-89ab-cdef-0123-456789abcdef"
			}
			_, err := remote.ReadAnalysis(t.Context(), time.Now(), rows, AnalysisView{View: "Tools", Snapshot: true})
			must(t, err)
			if tc.oldHost && calls != 2 || !tc.oldHost && calls != 1 {
				t.Fatal("unexpected retry count", calls)
			}
		})
	}
}
