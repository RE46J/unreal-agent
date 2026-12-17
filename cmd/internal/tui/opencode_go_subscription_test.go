//go:build !disable_opencode_go

package tui

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/opencodego"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func TestOpenCodeGoUsageFromHTTPToFooter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /inference/go/openai/v1/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"fixture-response\",\"status\":\"completed\",\"output\":[]}}\n\n")
		case "GET /inference/go/v1/usage":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"usage":{
				"rolling":{"status":"ok","percent":30,"resetsAt":"2026-11-21T15:00:00.000Z"},
				"weekly":{"status":"rate-limited","percent":100,"resetsAt":"2026-11-23T00:00:00.000Z"},
				"monthly":{"status":"ok","percent":50,"resetsAt":"2026-12-01T00:00:00.000Z"}
			}}`)
		default:
			t.Error("unexpected HTTP route")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := opencodego.NewClient(opencodego.Config{APIKey: "fixture-key", BaseURL: server.URL + "/inference/go/openai/v1", MaxAttempts: new(1)})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	h, err := host.New(t.Context(), host.Config{Directory: t.TempDir(), Build: func(ctx context.Context, _ session.ID) (host.Runtime, error) {
		return host.Runtime{Builder: contextbuilder.NewBuilder(), LLM: client, Tools: tool.NewRegistry(tool.StaticTranslators{}), Operations: operation.NewLocalOperationManager(ctx)}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	owner, err := h.Create(t.Context(), host.Options{ID: "go-usage", Policy: permission.Unrestricted(), Initial: []inbox.Input{
		{ID: "fixture-prompt", Kind: inbox.InputExternal, Payload: []byte(`"hello"`)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var view host.View
	waitFor(t, func() bool {
		view, err = owner.InspectBefore(0, 32)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range view.History.Items {
			if r, ok := item.Data.(sessionstore.HostRecord); ok && r.Activity != nil && r.Activity.Kind == llm.ActivitySubscriptionUsage {
				if r.Kind != sessionstore.HostActivity || r.Activity.Provider != opencodego.ProviderID || r.Activity.ID == "" || len(r.Activity.Subscription) != 3 {
					t.Fatalf("invalid canonical activity: %+v", r.Activity)
				}
				return true
			}
		}
		return false
	})
	m := NewModel(owner.ID)
	if err := m.seedTail(view); err != nil {
		t.Fatal(err)
	}
	s := m.Snapshot()
	u := UIState{View: ViewChat, Now: time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC), Theme: Theme{Plain: true}}
	windows := subscriptionWindows(s, u)
	for i, want := range []struct {
		window, reset string
		left          float64
	}{
		{"five_hour", "2026-11-21T15:00:00Z", 70},
		{"seven_day", "2026-11-23T00:00:00Z", 0},
		{"monthly", "2026-12-01T00:00:00Z", 50},
	} {
		index := len(windows) - 3 + i
		if index < 0 {
			t.Fatalf("missing projected windows: %+v", windows)
		}
		w := windows[index]
		if w.Provider != opencodego.ProviderID || w.Window != want.window || w.State != "observed" || w.UsedPercent == nil ||
			remainingPercent(*w.UsedPercent) != want.left || w.ResetsAt.Format(time.RFC3339) != want.reset {
			t.Errorf("projected %s = %+v", want.window, w)
		}
	}
	for _, tc := range []struct {
		ascii bool
		want  string
	}{
		{false, "OpenCode Go 5h 残り70% · 週 残り0% · 月 残り50%"},
		{true, "OpenCode Go 5h left 70% / 7d left 0% / month left 50%"},
	} {
		u.Theme.ASCII = tc.ascii
		bar := usagePanelText(s, u, makeLayout(160, 40)).plain()
		if !strings.Contains(bar, tc.want) {
			t.Errorf("footer missing %q: %s", tc.want, bar)
		}
	}
}
