package gateway

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/session"
)

type decoderMemoryTransport func(*http.Request) (*http.Response, error)

func (f decoderMemoryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGatewayDecoderMemoryStreamLifecycle(t *testing.T) {
	c := NewClient("unused")
	c.EnableDecoderMemory()
	// Feed synthetic frames through the real client without a socket or Host.
	c.http.Transport = decoderMemoryTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		switch r.URL.Path {
		case "/v1/subscribe":
			body := &decoderMemoryBody{request: r, first: strings.NewReader(`{"View":{"Generation":"g","Running":true,"Failure":"` + strings.Repeat("z", 100<<10) + `"}}`)}
			return &http.Response{StatusCode: 200, Body: body}, nil
		case "/v1/extension":
			body := &decoderMemoryBody{request: r, first: strings.NewReader(`{"page":"` + strings.Repeat("x", 100<<10) + `"}`)}
			return &http.Response{StatusCode: 200, Body: body}, nil
		default:
			return nil, fmt.Errorf("unexpected route %s", r.URL.Path)
		}
	})
	sub, err := c.Subscribe(t.Context(), session.ID("synthetic"), 0, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	first := c.DecoderMemorySnapshot()
	if first.SubscribeActive != 1 || first.SubscribeCapacityBytes < 100<<10 || first.OtherActive != 0 {
		t.Fatalf("initial Subscribe did not populate decoder capacity: %+v", first)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err = c.ExtensionPages(ctx, []byte(`{}`), func(_ jsontext.Value) error {
		got := c.DecoderMemorySnapshot()
		if got.OtherActive != 1 || got.OtherCapacityBytes < 100<<10 || got.SubscribeCapacityBytes != first.SubscribeCapacityBytes {
			t.Errorf("concurrent method buckets: %+v", got)
		}
		return errStopDecoderMemoryTest
	})
	if err != errStopDecoderMemoryTest {
		t.Fatalf("ExtensionPages: %v", err)
	}
	if got := c.DecoderMemorySnapshot(); got.SubscribeActive != first.SubscribeActive || got.SubscribeCapacityBytes != first.SubscribeCapacityBytes || got.OtherActive != 0 || got.OtherCapacityBytes != 0 {
		t.Fatalf("closed ExtensionPages left a tracked decoder: %+v", got)
	}
	sub.Cancel()
	<-sub.Events
	if got := c.DecoderMemorySnapshot(); got.SubscribeActive != 0 || got.OtherActive != 0 || got.SubscribeCapacityBytes != 0 || got.OtherCapacityBytes != 0 {
		t.Fatalf("closed Subscribe left a tracked decoder: %+v", got)
	}
}

var errStopDecoderMemoryTest = errors.New("end synthetic stream")

type decoderMemoryBody struct {
	request *http.Request
	first   *strings.Reader
}

func (b *decoderMemoryBody) Read(p []byte) (int, error) {
	if b.first.Len() > 0 {
		return b.first.Read(p)
	}
	<-b.request.Context().Done()
	return 0, b.request.Context().Err()
}

func (b *decoderMemoryBody) Close() error { return nil }
