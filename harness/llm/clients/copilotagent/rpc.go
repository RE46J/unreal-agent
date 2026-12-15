package copilotagent

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// maxFrame bounds one JSON-RPC message, as claudeagent bounds one stream-json
// line.
const maxFrame = 64 << 20

// maxHeaders bounds the header lines of one frame; the CLI sends one or two.
const maxHeaders = 32

const (
	codeMethodNotFound = -32601
	codeInternalError  = -32603
)

// errClosed is the end of the connection: the CLI exited or closed its
// stdout, or its stdin no longer takes a request. Calls get it, possibly
// wrapped; test with errors.Is.
var errClosed = errors.New("Copilot CLI: the JSON-RPC stream ended")

// rpcError is a JSON-RPC error response, from the CLI or to it.
type rpcError struct {
	Code    int64          `json:"code"`
	Message string         `json:"message"`
	Data    jsontext.Value `json:"data,omitzero"`
}

func (e *rpcError) Error() string {
	return "Copilot CLI: JSON-RPC error " + strconv.FormatInt(e.Code, 10) + ": " + e.Message
}

// methodNotFound is what handler.request returns for a method it does not
// serve.
func methodNotFound(method string) *rpcError {
	return &rpcError{Code: codeMethodNotFound, Message: "method not found: " + method}
}

func malformed(message string) error { return &Error{Code: "malformed_stream", Message: message} }

// jsonOptions read and write JSON as the CLI's JavaScript does: JSON.stringify
// writes a lone surrogate (a string cut between the halves of a pair) as an
// escape, and JSON.parse keeps the last of duplicate names. The strict
// defaults would turn one such frame into a broken connection, and a prompt
// with invalid UTF-8 into a failed request; invalid text becomes U+FFFD.
var jsonOptions = json.JoinOptions(jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))

// decodeJSON decodes JSON from the CLI (params, results, event data) with
// jsonOptions. Use it, not json.Unmarshal, for everything the CLI sends.
func decodeJSON(data []byte, v any) error { return json.Unmarshal(data, v, jsonOptions) }

// handler receives what the CLI sends on its own. Either function may be nil.
// params stays valid after the call returns; decode it with decodeJSON.
type handler struct {
	// notify gets each notification in arrival order on the reading
	// goroutine, so it must return quickly.
	notify func(method string, params jsontext.Value)
	// request answers one request from the CLI on its own goroutine. ctx ends
	// when the connection does, and process.close waits for the answer, so
	// request must return once ctx ends. A returned *rpcError goes to the CLI
	// as it is; any other error goes as an internal error.
	request func(ctx context.Context, method string, params jsontext.Value) (any, error)
}

// conn is one Content-Length framed JSON-RPC 2.0 connection to the CLI.
type conn struct {
	w       io.Writer
	h       handler
	writeMu sync.Mutex
	nextID  atomic.Int64

	mu      sync.Mutex
	pending map[int64]chan reply // nil once reading has ended
	ended   error

	done    chan struct{}
	ctx     context.Context // ends when reading ends
	cancel  context.CancelFunc
	workers sync.WaitGroup // answers to the CLI's requests
}

type reply struct {
	result jsontext.Value
	err    error
}

// message is any JSON-RPC 2.0 message the CLI sends.
type message struct {
	ID     jsontext.Value `json:"id,omitzero"`
	Method string         `json:"method,omitzero"`
	Params jsontext.Value `json:"params,omitzero"`
	Result jsontext.Value `json:"result,omitzero"`
	Error  *rpcError      `json:"error,omitzero"`
}

type outRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type outResult struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Result  any            `json:"result"`
}

type outError struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Error   *rpcError      `json:"error"`
}

// newConn reads r until it ends and writes frames to w.
func newConn(r io.Reader, w io.Writer, h handler) *conn {
	ctx, cancel := context.WithCancel(context.Background())
	c := &conn{w: w, h: h, pending: map[int64]chan reply{}, done: make(chan struct{}), ctx: ctx, cancel: cancel}
	go c.read(bufio.NewReaderSize(r, 64<<10))
	return c
}

// call sends one request and decodes its result into result, which may be
// nil. It stops waiting when ctx ends; a later answer is dropped.
func (c *conn) call(ctx context.Context, method string, params, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if params == nil {
		params = struct{}{}
	}
	id := c.nextID.Add(1)
	answer := make(chan reply, 1)
	c.mu.Lock()
	if c.pending == nil {
		err := c.ended
		c.mu.Unlock()
		return err
	}
	c.pending[id] = answer
	c.mu.Unlock()
	if err := c.write(outRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}); err != nil {
		c.forget(id)
		return err
	}
	select {
	case r := <-answer:
		if r.err != nil {
			return r.err
		}
		if result == nil || len(r.result) == 0 {
			return nil
		}
		if err := decodeJSON(r.result, result); err != nil {
			return malformed(method + " result: " + err.Error())
		}
		return nil
	case <-ctx.Done():
		c.forget(id)
		return ctx.Err()
	}
}

func (c *conn) forget(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// closed is closed when reading has ended.
func (c *conn) closed() <-chan struct{} { return c.done }

// err says why reading ended: errClosed (maybe wrapped) or a malformed_stream
// Error. It is nil while reading continues.
func (c *conn) err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ended
}

// wait returns when reading has ended and every answer to the CLI's requests
// has returned.
func (c *conn) wait() {
	<-c.done
	c.workers.Wait()
}

// write sends one frame. A value that cannot be encoded is the caller's
// error; a failed write wraps errClosed.
func (c *conn) write(v any) error {
	body, err := json.Marshal(v, jsonOptions)
	if err != nil {
		return fmt.Errorf("Copilot CLI: encoding a JSON-RPC message: %w", err)
	}
	frame := make([]byte, 0, len(body)+32)
	frame = append(frame, "Content-Length: "...)
	frame = strconv.AppendInt(frame, int64(len(body)), 10)
	frame = append(frame, "\r\n\r\n"...)
	frame = append(frame, body...)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err = c.w.Write(frame); err != nil {
		return fmt.Errorf("%w: %w", errClosed, err)
	}
	return nil
}

func (c *conn) read(r *bufio.Reader) {
	var err error
	for err == nil {
		var body []byte
		if body, err = readFrame(r); err != nil {
			break
		}
		var m message
		if decodeJSON(body, &m) != nil {
			err = malformed("a JSON-RPC message is not valid JSON")
			break
		}
		c.dispatch(m)
	}
	var bad *Error
	if !errors.As(err, &bad) {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			err = errClosed
		} else {
			err = fmt.Errorf("%w: %w", errClosed, err)
		}
	}
	c.mu.Lock()
	c.ended = err
	waiting := c.pending
	c.pending = nil
	c.mu.Unlock()
	c.cancel()
	for _, answer := range waiting {
		answer <- reply{err: err}
	}
	close(c.done)
}

func (c *conn) dispatch(m message) {
	hasID := len(m.ID) > 0 && m.ID.Kind() != 'n'
	switch {
	case m.Method != "" && hasID:
		c.workers.Go(func() { c.answer(m.ID, m.Method, m.Params) })
	case m.Method != "":
		if c.h.notify != nil {
			c.h.notify(m.Method, m.Params)
		}
	case hasID:
		id, err := strconv.ParseInt(string(m.ID), 10, 64)
		if err != nil {
			return
		}
		c.mu.Lock()
		answer := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if answer == nil {
			return // the caller stopped waiting
		}
		if m.Error != nil {
			answer <- reply{err: m.Error}
		} else {
			answer <- reply{result: m.Result}
		}
	}
}

func (c *conn) answer(id jsontext.Value, method string, params jsontext.Value) {
	var result any
	var err error = methodNotFound(method)
	if c.h.request != nil {
		result, err = c.h.request(c.ctx, method, params)
	}
	if err == nil {
		if err = c.write(outResult{JSONRPC: "2.0", ID: id, Result: result}); err == nil || errors.Is(err, errClosed) {
			return
		}
		// The result could not be encoded: the CLI still gets an answer.
	}
	var failure *rpcError
	if !errors.As(err, &failure) {
		failure = &rpcError{Code: codeInternalError, Message: err.Error()}
	}
	_ = c.write(outError{JSONRPC: "2.0", ID: id, Error: failure})
}

// readFrame reads one Content-Length framed message body. Header names are
// case-insensitive; headers other than Content-Length are skipped.
func readFrame(r *bufio.Reader) ([]byte, error) {
	length := int64(-1)
	for headers := 0; ; {
		line, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			return nil, malformed("a JSON-RPC header line is too long")
		}
		if err != nil {
			if errors.Is(err, io.EOF) && (headers > 0 || len(line) > 0) {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		text := strings.TrimRight(string(line), "\r\n")
		if text == "" {
			if headers == 0 {
				continue
			}
			break
		}
		if headers++; headers > maxHeaders {
			return nil, malformed("a JSON-RPC frame has too many headers")
		}
		name, value, ok := strings.Cut(text, ":")
		if !ok {
			return nil, malformed("a JSON-RPC header has no colon")
		}
		if !strings.EqualFold(strings.TrimSpace(name), "Content-Length") {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || n < 0 {
			return nil, malformed("a JSON-RPC frame has an invalid Content-Length")
		}
		if n > maxFrame {
			return nil, malformed("a JSON-RPC message is too long")
		}
		length = n
	}
	if length < 0 {
		return nil, malformed("a JSON-RPC frame has no Content-Length")
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return body, nil
}
