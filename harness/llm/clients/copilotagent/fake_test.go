package copilotagent

import (
	"bufio"
	"embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The test binary doubles as a scripted stand-in for the copilot CLI: a
// launch whose binary is this test binary and whose environment names a
// scenario in fakeScenarioEnv runs that scenario instead of the tests. It
// speaks Content-Length framed JSON-RPC on stdin and stdout, like
// `copilot --headless --stdio`.
//
// To add a scenario without touching this file, register it from another
// _test.go file:
//
//	func init() {
//		fakeScenarios["turn_basic"] = func(f *fakeCLI) int {
//			f.handshake(protocolVersion)
//			create := f.expect(methodSessionCreate)
//			f.reply(create, map[string]any{"sessionId": f.sessionID(create)})
//			send := f.expect(methodSessionSend)
//			f.reply(send, map[string]any{"messageId": "m1"})
//			f.event(f.sessionID(send), eventMessageDelta, map[string]any{"messageId": "m1", "deltaContent": "Hi"})
//			f.event(f.sessionID(send), eventIdle, map[string]any{})
//			return f.serve(nil)
//		}
//	}
//
// and start it with startFake(t, "turn_basic") or fakeLaunch. A script
// returns the fake's exit code; fakeCLI.failf reports a broken expectation on
// stderr, which start and Respond surface as the CLI's last stderr line.
func TestMain(m *testing.M) {
	if scenario := os.Getenv(fakeScenarioEnv); scenario != "" {
		os.Exit(runFake(scenario, os.Args[1:]))
	}
	os.Exit(m.Run())
}

const (
	// fakeScenarioEnv names the scenario the fake CLI runs.
	fakeScenarioEnv = "COPILOTAGENT_FAKE"
	// fakeRecordEnv names a file where the fake writes its arguments and the
	// names of its environment variables, as JSON (fakeRecord).
	fakeRecordEnv = "COPILOTAGENT_RECORD"
	// fakeLogEnv names a file where scripts append the steps they saw
	// (fakeCLI.logf), so a test can check what reached the CLI.
	fakeLogEnv = "COPILOTAGENT_LOG"
)

// fakeScenarios maps a scenario name to the fake CLI's script.
var fakeScenarios = map[string]func(f *fakeCLI) int{}

//go:embed testdata/*.json
var fakeData embed.FS

// fakeJSON returns testdata/name: small JSON copied by hand from the
// 2026-12-07 wire records, with no login, email, token, organization, user
// path or opaque request ID.
func fakeJSON(name string) jsontext.Value {
	data, err := fakeData.ReadFile("testdata/" + name)
	if err != nil {
		panic(err)
	}
	return jsontext.Value(data)
}

type fakeRecord struct {
	Args []string `json:"args"`
	Env  []string `json:"env"` // names only
	// EnvValues keeps the values of the Unreal markers a test sets itself:
	// this turn's Host socket and Session, never a credential.
	EnvValues map[string]string `json:"envValues,omitzero"`
}

// recordedValues are the environment names whose values the fake keeps.
var recordedValues = []string{"UNREAL_AGENT_SOCKET", "UNREAL_AGENT_SESSION"}

func runFake(scenario string, args []string) int {
	if path := os.Getenv(fakeRecordEnv); path != "" {
		record := fakeRecord{Args: args, EnvValues: map[string]string{}}
		for _, kv := range os.Environ() {
			name, value, _ := strings.Cut(kv, "=")
			record.Env = append(record.Env, name)
			if slices.Contains(recordedValues, name) {
				record.EnvValues[name] = value
			}
		}
		data, _ := json.Marshal(record)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "fake:", err)
			return 2
		}
	}
	script := fakeScenarios[scenario]
	if script == nil {
		fmt.Fprintln(os.Stderr, "fake: no scenario", scenario)
		return 2
	}
	f := &fakeCLI{fakePeer: newFakePeer(os.Stdin, os.Stdout), args: args}
	return script(f)
}

// fakeCLI is the fake CLI's side of the connection.
type fakeCLI struct {
	*fakePeer
	args []string
}

// logf appends one line to the fakeLogEnv file.
func (f *fakeCLI) logf(format string, args ...any) {
	path := os.Getenv(fakeLogEnv)
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	fmt.Fprintf(file, format+"\n", args...)
}

// failf reports a broken expectation and returns the exit code for it.
func (f *fakeCLI) failf(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, "fake: "+format+"\n", args...)
	return 3
}

// expect returns the next request, which must call method, and logs the
// method; see fakePeer.expect.
func (f *fakeCLI) expect(method string) *fakeMessage {
	m := f.fakePeer.expect(method)
	if m != nil {
		f.logf("%s", method)
	}
	return m
}

// handshake answers connect with the given protocol version.
func (f *fakeCLI) handshake(protocol int) bool {
	m := f.expect(methodConnect)
	if m == nil {
		return false
	}
	f.reply(m, map[string]any{"ok": true, "protocolVersion": protocol, "version": "1.0.121", "taskKinds": []string{"agent", "shell", "client"}})
	return true
}

// serve logs each request's method and answers it from results until stdin
// ends. A *rpcError result is sent as an error; runtime.shutdown gets null
// unless results say otherwise, and a method missing from results gets
// -32601. It logs "eof" at the end and returns 0.
func (f *fakeCLI) serve(results map[string]any) int {
	for m := f.next(); m != nil; m = f.next() {
		if !m.isRequest() {
			continue
		}
		f.logf("%s", m.Method)
		if result, ok := results[m.Method]; ok {
			if failure, isError := result.(*rpcError); isError {
				f.fail(m, failure.Code, failure.Message)
			} else {
				f.reply(m, result)
			}
			continue
		}
		if m.Method == methodShutdown {
			f.reply(m, nil)
			continue
		}
		f.fail(m, codeMethodNotFound, "Unhandled method "+m.Method)
	}
	f.logf("eof")
	return 0
}

// fakePeer is one end of a framed JSON-RPC connection, for the fake CLI and
// for tests that drive conn directly.
type fakePeer struct {
	in      *bufio.Reader
	mu      sync.Mutex // one frame at a time
	out     io.Writer
	backlog []*fakeMessage // read while waiting for an answer
	nextID  int
}

func newFakePeer(r io.Reader, w io.Writer) *fakePeer {
	return &fakePeer{in: bufio.NewReader(r), out: w}
}

type fakeMessage struct {
	JSONRPC string         `json:"jsonrpc,omitzero"`
	ID      jsontext.Value `json:"id,omitzero"`
	Method  string         `json:"method,omitzero"`
	Params  jsontext.Value `json:"params,omitzero"`
	Result  jsontext.Value `json:"result,omitzero"`
	Error   *rpcError      `json:"error,omitzero"`
}

func (m *fakeMessage) isRequest() bool { return m.Method != "" && len(m.ID) > 0 }

// next returns the next message from the other side, or nil when it ends.
func (p *fakePeer) next() *fakeMessage {
	if len(p.backlog) > 0 {
		m := p.backlog[0]
		p.backlog = p.backlog[1:]
		return m
	}
	body, err := readFrame(p.in)
	if err != nil {
		return nil
	}
	var m fakeMessage
	if decodeJSON(body, &m) != nil {
		return nil
	}
	return &m
}

// expect returns the next request, which must call method. Anything else
// before it is skipped, except another request, which ends the wait with nil.
func (p *fakePeer) expect(method string) *fakeMessage {
	for m := p.next(); m != nil; m = p.next() {
		if !m.isRequest() {
			continue
		}
		if m.Method == method {
			return m
		}
		fmt.Fprintf(os.Stderr, "fake: expected %s, got %s\n", method, m.Method)
		return nil
	}
	return nil
}

// decode reads m's params into v.
func (p *fakePeer) decode(m *fakeMessage, v any) error {
	return decodeJSON(m.Params, v)
}

// sessionID is the sessionId in m's params.
func (p *fakePeer) sessionID(m *fakeMessage) string {
	var ref sessionRef
	_ = decodeJSON(m.Params, &ref)
	return ref.SessionID
}

func (p *fakePeer) send(v any) {
	body, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprintf(p.out, "Content-Length: %d\r\n\r\n", len(body))
	_, _ = p.out.Write(body)
}

// reply answers request m with result.
func (p *fakePeer) reply(m *fakeMessage, result any) {
	p.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
}

// fail answers request m with a JSON-RPC error.
func (p *fakePeer) fail(m *fakeMessage, code int64, message string) {
	p.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": code, "message": message}})
}

// notify sends a notification.
func (p *fakePeer) notify(method string, params any) {
	p.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

var fakeEventSequence struct {
	sync.Mutex
	n int
}

// event sends one session.event notification in the CLI's envelope.
func (p *fakePeer) event(sessionID, eventType string, data any) {
	fakeEventSequence.Lock()
	fakeEventSequence.n++
	id := "event-" + strconv.Itoa(fakeEventSequence.n)
	fakeEventSequence.Unlock()
	p.notify(notificationSessionEvent, map[string]any{"sessionId": sessionID, "event": map[string]any{
		"type": eventType, "data": data, "id": id, "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "parentId": nil,
	}})
}

// ask sends a request to the other side and waits for its answer. Messages
// that arrive meanwhile are kept for next. It returns nil when the
// connection ends first.
func (p *fakePeer) ask(method string, params any) *fakeMessage {
	p.nextID++
	id := "fake-" + strconv.Itoa(p.nextID)
	p.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	var kept []*fakeMessage
	defer func() { p.backlog = append(p.backlog, kept...) }()
	for {
		body, err := readFrame(p.in)
		if err != nil {
			return nil
		}
		var m fakeMessage
		if decodeJSON(body, &m) != nil {
			return nil
		}
		if m.Method == "" && string(m.ID) == strconv.Quote(id) {
			return &m
		}
		kept = append(kept, &m)
	}
}

// fakeLaunch is a launch of this test binary as the fake CLI running
// scenario, in a temporary directory, with env added to the test's own
// environment. Its record and log files are returned with it.
func fakeLaunch(t *testing.T, scenario string, env ...string) (launch, fakeFiles) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := fakeFiles{record: filepath.Join(dir, "record.json"), log: filepath.Join(dir, "log.txt")}
	work := filepath.Join(dir, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	all := append(slices.Clone(os.Environ()), fakeScenarioEnv+"="+scenario, fakeRecordEnv+"="+files.record, fakeLogEnv+"="+files.log)
	return launch{binary: binary, dir: work, env: environment(append(all, env...))}, files
}

type fakeFiles struct{ record, log string }

// startFake starts the fake CLI and stops it when the test ends.
func startFake(t *testing.T, scenario string, env ...string) (*process, fakeFiles) {
	t.Helper()
	l, files := fakeLaunch(t, scenario, env...)
	p, err := start(t.Context(), l)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.close)
	return p, files
}

func (f fakeFiles) readRecord(t *testing.T) fakeRecord {
	t.Helper()
	data, err := os.ReadFile(f.record)
	if err != nil {
		t.Fatal(err)
	}
	var record fakeRecord
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	return record
}

func (f fakeFiles) readLog(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(f.log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}
