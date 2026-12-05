package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
)

func TestFrameMemoryCountsEncodedBytesWithFixedMethodIdentifiers(t *testing.T) {
	before := FrameMemorySnapshot()
	initial := httptest.NewRecorder()
	if err := writeFrame(initial, frameSubscribe, frame{View: &host.View{Failure: strings.Repeat("synthetic-view-", 300)}}); err != nil {
		t.Fatal(err)
	}
	other := httptest.NewRecorder()
	if err := writeFrame(other, frameSubscribe, frame{Event: &host.Event{Kind: "gap"}}); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		frame := []byte(`{"Answer":"` + strings.Repeat("x", 10000/(i+1)) + `"}` + "\n")
		ObserveExtensionFrame(int64(len(frame)))
	}
	unknown := httptest.NewRecorder()
	if err := writeFrame(unknown, frameMethodForPath("/tmp/private-session-id"), frame{Error: "unknown_method"}); err != nil {
		t.Fatal(err)
	}
	after := FrameMemorySnapshot()
	n := uint64(initial.Body.Len())
	if after.SubscribeInitialBytes-before.SubscribeInitialBytes != n || after.SubscribeInitialMaxBytes != max(before.SubscribeInitialMaxBytes, n) || !strings.HasSuffix(initial.Body.String(), "\n") {
		t.Fatalf("initial wire bytes=%d before=%+v after=%+v", n, before, after)
	}
	if got, want := after.MaxBytesByMethod["subscribe"], max(before.MaxBytesByMethod["subscribe"], n); got != want {
		t.Fatalf("subscribe max=%d want=%d", got, want)
	}
	if got, want := after.MaxBytesByMethod["extension"], max(before.MaxBytesByMethod["extension"], uint64(len("{\"Answer\":\"\"}\n")+10000)); got != want {
		t.Fatalf("extension max=%d want=%d", got, want)
	}
	for key := range after.MaxBytesByMethod {
		if strings.Contains(key, "/") || key == "" {
			t.Fatalf("unexpected diagnostic method key %q", key)
		}
	}
	delete(after.MaxBytesByMethod, "subscribe")
	if FrameMemorySnapshot().MaxBytesByMethod["subscribe"] == 0 {
		t.Fatal("snapshot exposes collector state")
	}
}

func TestFrameMemoryHandlerRoutes(t *testing.T) {
	// An invalid request still produces an encoded product-method reply; an
	// arbitrary path with that same failure must not become a diagnostic key.
	handler := Handler(Config{})
	for _, path := range []string{"/v1/permissions", "/v1/host/restart", "/tmp/synthetic-unknown"} {
		r := httptest.NewRequest(http.MethodPost, "http://localhost"+path, strings.NewReader("{"))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		method := frameMethodForPath(path)
		if method != frameUnknown && FrameMemorySnapshot().MaxBytesByMethod[frameMethods[method]] < uint64(w.Body.Len()) {
			t.Fatalf("method %q did not record its %d-byte reply", frameMethods[method], w.Body.Len())
		}
	}
}
