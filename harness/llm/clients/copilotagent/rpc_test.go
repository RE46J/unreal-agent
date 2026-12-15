package copilotagent

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// testConn connects a conn to a fakePeer over two in-memory pipes.
func testConn(t *testing.T, h handler) (*conn, *fakePeer, *io.PipeWriter) {
	t.Helper()
	connIn, peerOut := io.Pipe()
	peerIn, connOut := io.Pipe()
	c := newConn(connIn, connOut, h)
	t.Cleanup(func() {
		peerOut.Close()
		peerIn.Close()
		<-c.closed()
	})
	return c, newFakePeer(peerIn, peerOut), peerOut
}

func TestReadFrame(t *testing.T) {
	for _, tc := range []struct {
		name, input, body string
		malformed         bool
		err               error
	}{
		{name: "canonical", input: "Content-Length: 2\r\n\r\n{}", body: "{}"},
		{name: "lower case", input: "content-length: 2\r\n\r\n{}", body: "{}"},
		{name: "upper case, no space", input: "CONTENT-LENGTH:2\r\n\r\n{}", body: "{}"},
		{name: "content type after", input: "Content-Length: 2\r\nContent-Type: application/vscode-jsonrpc; charset=utf-8\r\n\r\n{}", body: "{}"},
		{name: "content type before", input: "Content-Type: application/json\r\nContent-Length: 2\r\n\r\n{}", body: "{}"},
		{name: "bare newlines", input: "Content-Length: 2\n\n{}", body: "{}"},
		{name: "blank line before headers", input: "\r\nContent-Length: 2\r\n\r\n{}", body: "{}"},
		{name: "limit", input: "Content-Length: " + strconv.Itoa(maxFrame) + "\r\n\r\n", err: io.ErrUnexpectedEOF},
		{name: "over the limit", input: "Content-Length: " + strconv.Itoa(maxFrame+1) + "\r\n\r\n", malformed: true},
		{name: "no length", input: "Content-Type: application/json\r\n\r\n{}", malformed: true},
		{name: "negative length", input: "Content-Length: -1\r\n\r\n", malformed: true},
		{name: "bad length", input: "Content-Length: two\r\n\r\n{}", malformed: true},
		{name: "no colon", input: "Content-Length 2\r\n\r\n{}", malformed: true},
		{name: "too many headers", input: strings.Repeat("X-A: b\r\n", maxHeaders+1) + "Content-Length: 2\r\n\r\n{}", malformed: true},
		{name: "header line too long", input: "X-A: " + strings.Repeat("b", 70<<10) + "\r\nContent-Length: 2\r\n\r\n{}", malformed: true},
		{name: "end before body", input: "Content-Length: 5\r\n\r\n{}", err: io.ErrUnexpectedEOF},
		{name: "end in headers", input: "Content-Length: 2\r\n", err: io.ErrUnexpectedEOF},
		{name: "end in a header line", input: "Content-Len", err: io.ErrUnexpectedEOF},
		{name: "end between frames", input: "", err: io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := readFrame(bufio.NewReaderSize(strings.NewReader(tc.input), 64<<10))
			var bad *Error
			switch {
			case tc.malformed:
				if !errors.As(err, &bad) || bad.Code != "malformed_stream" {
					t.Fatalf("err = %v, want malformed_stream", err)
				}
			case tc.err != nil:
				if !errors.Is(err, tc.err) {
					t.Fatalf("err = %v, want %v", err, tc.err)
				}
			case err != nil || string(body) != tc.body:
				t.Fatalf("body %q, err %v; want %q", body, err, tc.body)
			}
		})
	}
}

func TestConnReadsFramesThatArriveInPieces(t *testing.T) {
	got := make(chan string, 2)
	c, _, peerOut := testConn(t, handler{notify: func(method string, params jsontext.Value) { got <- method + string(params) }})
	first := `{"jsonrpc":"2.0","method":"a.b","params":{"x":1}}`
	second := `{"jsonrpc":"2.0","method":"c.d","params":{"x":2}}`
	frames := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(first), first) +
		fmt.Sprintf("content-length: %d\r\ncontent-type: application/json\r\n\r\n%s", len(second), second)
	go func() {
		// One byte per write: every split point, in headers and in bodies.
		for i := range len(frames) {
			if _, err := io.WriteString(peerOut, frames[i:i+1]); err != nil {
				return
			}
		}
	}()
	for _, want := range []string{`a.b{"x":1}`, `c.d{"x":2}`} {
		if g := <-got; g != want {
			t.Fatalf("got %s, want %s", g, want)
		}
	}
	if err := c.err(); err != nil {
		t.Fatal(err)
	}
}

func TestConnMatchesOutOfOrderReplies(t *testing.T) {
	c, peer, _ := testConn(t, handler{})
	go func() {
		first, second := peer.next(), peer.next()
		if first == nil || second == nil {
			return
		}
		// Answer the later request first; each result names its method.
		peer.reply(second, map[string]string{"method": second.Method})
		peer.reply(first, map[string]string{"method": first.Method})
	}()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, method := range []string{"first.call", "second.call"} {
		wg.Go(func() {
			var result struct {
				Method string `json:"method"`
			}
			if err := c.call(t.Context(), method, map[string]int{"n": 1}, &result); err != nil {
				errs <- err
				return
			}
			if result.Method != method {
				errs <- fmt.Errorf("%s got the answer for %s", method, result.Method)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestConnReturnsErrorReplies(t *testing.T) {
	c, peer, _ := testConn(t, handler{})
	go func() {
		if m := peer.next(); m != nil {
			peer.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32000, "message": "boom", "data": map[string]int{"x": 1}}})
		}
	}()
	err := c.call(t.Context(), "models.list", nil, nil)
	var failure *rpcError
	if !errors.As(err, &failure) || failure.Code != -32000 || failure.Message != "boom" || string(failure.Data) != `{"x":1}` {
		t.Fatalf("err = %#v", err)
	}
	if !strings.HasPrefix(err.Error(), "Copilot CLI: ") {
		t.Fatal(err.Error())
	}
}

func TestConnSendsParamsAsAnObject(t *testing.T) {
	c, peer, _ := testConn(t, handler{})
	got := make(chan *fakeMessage, 1)
	go func() {
		m := peer.next()
		got <- m
		if m != nil {
			peer.reply(m, nil)
		}
	}()
	var result struct{ OK bool }
	if err := c.call(t.Context(), methodShutdown, nil, &result); err != nil {
		t.Fatal(err)
	}
	m := <-got
	if m.JSONRPC != "2.0" || m.Method != methodShutdown || string(m.Params) != "{}" || string(m.ID) != "1" {
		t.Fatalf("request %+v params %s id %s", m, m.Params, m.ID)
	}
}

func TestConnAnswersRequestsFromTheCLI(t *testing.T) {
	release := make(chan struct{})
	notified := make(chan struct{})
	request := func(ctx context.Context, method string, params jsontext.Value) (any, error) {
		switch method {
		case "echo.params":
			return params, nil
		case "rpc.failure":
			return nil, &rpcError{Code: -32000, Message: "refused", Data: jsontext.Value(`"why"`)}
		case "plain.failure":
			return nil, errors.New("broken")
		case "slow":
			select {
			case <-release:
				return "released", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return nil, methodNotFound(method)
	}
	notify := func(method string, _ jsontext.Value) {
		if method == "while.slow" {
			close(notified)
		}
	}
	_, peer, _ := testConn(t, handler{notify: notify, request: request})

	answer := peer.ask("echo.params", map[string]int{"n": 7})
	if answer == nil || answer.Error != nil || string(answer.Result) != `{"n":7}` {
		t.Fatalf("echo: %+v", answer)
	}
	answer = peer.ask("rpc.failure", nil)
	if answer == nil || answer.Error == nil || answer.Error.Code != -32000 || answer.Error.Message != "refused" || string(answer.Error.Data) != `"why"` {
		t.Fatalf("rpc failure: %+v", answer)
	}
	answer = peer.ask("plain.failure", nil)
	if answer == nil || answer.Error == nil || answer.Error.Code != codeInternalError || answer.Error.Message != "broken" {
		t.Fatalf("plain failure: %+v", answer)
	}
	answer = peer.ask("no.such.method", nil)
	if answer == nil || answer.Error == nil || answer.Error.Code != codeMethodNotFound {
		t.Fatalf("unknown method: %+v", answer)
	}

	// A request being answered does not hold up reading: a notification sent
	// after it arrives while the answer waits.
	peer.send(map[string]any{"jsonrpc": "2.0", "id": 99, "method": "slow"})
	peer.notify("while.slow", nil)
	<-notified
	close(release)
	m := peer.next()
	if m == nil || string(m.ID) != "99" || string(m.Result) != `"released"` {
		t.Fatalf("slow answer: %+v", m)
	}
}

func TestConnWithoutRequestHandlerAnswersMethodNotFound(t *testing.T) {
	_, peer, _ := testConn(t, handler{})
	answer := peer.ask("hooks.invoke", map[string]string{"hookType": "preToolUse"})
	if answer == nil || answer.Error == nil || answer.Error.Code != codeMethodNotFound {
		t.Fatalf("%+v", answer)
	}
}

func TestConnDeliversNotificationsInOrder(t *testing.T) {
	var got []string
	c, peer, peerOut := testConn(t, handler{notify: func(method string, params jsontext.Value) {
		got = append(got, method+":"+string(params))
	}})
	var want []string
	for i := range 200 {
		method := notificationSessionEvent
		switch i % 10 {
		case 3:
			method = "session.lifecycle"
		case 7:
			method = "host.event"
		}
		peer.notify(method, map[string]int{"n": i})
		want = append(want, fmt.Sprintf(`%s:{"n":%d}`, method, i))
	}
	peerOut.Close()
	c.wait()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got %d notifications out of order or changed", len(got))
	}
}

func TestConnEndFailsWaitingCalls(t *testing.T) {
	c, peer, peerOut := testConn(t, handler{})
	received := make(chan struct{})
	go func() {
		if peer.next() != nil {
			close(received)
		}
	}()
	result := make(chan error, 1)
	go func() { result <- c.call(t.Context(), "models.list", nil, nil) }()
	<-received
	peerOut.Close() // the CLI exits without answering
	if err := <-result; !errors.Is(err, errClosed) {
		t.Fatalf("waiting call: %v", err)
	}
	if err := c.call(t.Context(), "auth.getStatus", nil, nil); !errors.Is(err, errClosed) {
		t.Fatalf("later call: %v", err)
	}
	if !errors.Is(c.err(), errClosed) {
		t.Fatal(c.err())
	}
}

func TestConnMalformedStreamFailsWaitingCalls(t *testing.T) {
	c, peer, peerOut := testConn(t, handler{})
	received := make(chan struct{})
	go func() {
		if peer.next() != nil {
			close(received)
		}
	}()
	result := make(chan error, 1)
	go func() { result <- c.call(t.Context(), "models.list", nil, nil) }()
	<-received
	go io.WriteString(peerOut, "Content-Length: 5\r\n\r\nnot j")
	var bad *Error
	if err := <-result; !errors.As(err, &bad) || bad.Code != "malformed_stream" {
		t.Fatalf("waiting call: %v", err)
	}
	if !errors.As(c.err(), &bad) {
		t.Fatal(c.err())
	}
}

func TestConnStopsWaitingWhenContextEnds(t *testing.T) {
	c, peer, _ := testConn(t, handler{})
	requests := make(chan *fakeMessage)
	go func() {
		for m := peer.next(); m != nil; m = peer.next() {
			requests <- m
		}
		close(requests)
	}()
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { result <- c.call(ctx, "session.send", nil, nil) }()
	late := <-requests
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled call: %v", err)
	}
	// The late answer is dropped, and the connection keeps working.
	peer.reply(late, map[string]bool{"late": true})
	done := make(chan error, 1)
	var answer struct {
		Late bool `json:"late"`
	}
	go func() { done <- c.call(t.Context(), "session.abort", nil, &answer) }()
	next := <-requests
	peer.reply(next, map[string]bool{"late": false})
	if err := <-done; err != nil || answer.Late {
		t.Fatalf("next call: %v %+v", err, answer)
	}
	if err := c.call(ctx, "session.abort", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("call with an ended context: %v", err)
	}
}

func TestConnWritesWholeFramesConcurrently(t *testing.T) {
	c, peer, _ := testConn(t, handler{})
	go func() {
		for m := peer.next(); m != nil; m = peer.next() {
			if m.isRequest() {
				peer.reply(m, m.Params)
			}
		}
	}()
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := range 64 {
		wg.Go(func() {
			params := map[string]string{"text": strings.Repeat(strconv.Itoa(i), 1000+i)}
			var echoed map[string]string
			if err := c.call(t.Context(), "echo", params, &echoed); err != nil {
				errs <- err
				return
			}
			if echoed["text"] != params["text"] {
				errs <- fmt.Errorf("call %d got another call's answer", i)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestConnReadsJSONAsJavaScriptWritesIt(t *testing.T) {
	got := make(chan string, 1)
	c, peer, peerOut := testConn(t, handler{notify: func(_ string, params jsontext.Value) {
		var event sessionEventParams
		if err := decodeJSON(params, &event); err != nil {
			got <- err.Error()
			return
		}
		var delta messageDeltaData
		if err := decodeJSON(event.Event.Data, &delta); err != nil {
			got <- err.Error()
			return
		}
		got <- delta.DeltaContent
	}})
	// JSON.stringify of a string cut between the halves of a surrogate pair.
	notification := `{"jsonrpc":"2.0","method":"session.event","params":{"sessionId":"s","event":{"type":"assistant.message_delta","data":{"deltaContent":"cut \ud83d"}}}}`
	go fmt.Fprintf(peerOut, "Content-Length: %d\r\n\r\n%s", len(notification), notification)
	if text := <-got; text != "cut �" {
		t.Fatalf("delta = %q", text)
	}
	go func() {
		if m := peer.next(); m != nil {
			body := `{"jsonrpc":"2.0","id":` + string(m.ID) + `,"result":{"version":"1.0.121","version":"1.0.122","protocolVersion":4,"name":"\udc00"}}`
			fmt.Fprintf(peerOut, "Content-Length: %d\r\n\r\n%s", len(body), body)
		}
	}()
	var result connectResult
	if err := c.call(t.Context(), methodConnect, nil, &result); err != nil || result.Version != "1.0.122" || result.ProtocolVersion != 4 {
		t.Fatalf("result %+v, err %v", result, err)
	}
	if err := c.err(); err != nil {
		t.Fatal(err)
	}
}

func TestConnSendsInvalidUTF8AsReplacementCharacters(t *testing.T) {
	c, peer, _ := testConn(t, handler{})
	got := make(chan *fakeMessage, 1)
	go func() {
		m := peer.next()
		got <- m
		if m != nil {
			peer.reply(m, map[string]string{"messageId": "m1"})
		}
	}()
	if err := c.call(t.Context(), methodSessionSend, sendParams{SessionID: "s", Prompt: "bad \xff byte"}, nil); err != nil {
		t.Fatal(err)
	}
	var params sendParams
	if m := <-got; m == nil || decodeJSON(m.Params, &params) != nil || params.Prompt != "bad � byte" {
		t.Fatalf("the CLI got %+v", params)
	}
}

func TestConnUnencodableValuesDoNotBreakTheConnection(t *testing.T) {
	request := func(_ context.Context, method string, _ jsontext.Value) (any, error) {
		return map[string]any{"bad": make(chan int)}, nil
	}
	c, peer, _ := testConn(t, handler{request: request})
	err := c.call(t.Context(), "echo", map[string]any{"bad": func() {}}, nil)
	if err == nil || errors.Is(err, errClosed) {
		t.Fatalf("unencodable params: %v", err)
	}
	// The CLI still gets an answer when Unreal cannot encode its result.
	answer := peer.ask("permission.request", nil)
	if answer == nil || answer.Error == nil || answer.Error.Code != codeInternalError {
		t.Fatalf("answer: %+v", answer)
	}
	go func() {
		if m := peer.next(); m != nil {
			peer.reply(m, nil)
		}
	}()
	if err := c.call(t.Context(), methodShutdown, nil, nil); err != nil || c.err() != nil {
		t.Fatalf("the connection broke: %v %v", err, c.err())
	}
}

func TestConnRejectsAnUndecodableResult(t *testing.T) {
	c, peer, _ := testConn(t, handler{})
	go func() {
		if m := peer.next(); m != nil {
			peer.reply(m, map[string]string{"protocolVersion": "four"})
		}
	}()
	var result connectResult
	var bad *Error
	if err := c.call(t.Context(), methodConnect, nil, &result); !errors.As(err, &bad) || bad.Code != "malformed_stream" {
		t.Fatalf("err = %v", err)
	}
}
