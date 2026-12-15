package copilotagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// launchArgs start the CLI as the SDK does, minus its built-in MCP servers
// (U4). --no-auto-update is left out: it runs the launcher's bundled version
// instead of the one `copilot update` installed (1.0.91, protocol 3).
var launchArgs = []string{"--headless", "--stdio", "--disable-builtin-mcps"}

// The environment that tells the subagent command its Host and Session. The
// names match claudeagent.SubagentSocketEnv and SubagentSessionEnv.
const (
	subagentSocketEnv  = "UNREAL_AGENT_SOCKET"
	subagentSessionEnv = "UNREAL_AGENT_SESSION"
)

// droppedEnvironment is every variable the CLI must not inherit; add names
// here only. BYOK would bill an API key (U5, U32), COPILOT_OFFLINE assumes
// BYOK, the approval switches would bypass Unreal's permission (U6, U17,
// U21), and the model variables would override the model Unreal sends. The
// Unreal markers belong to this process; a child gets its own (stage 2).
// A Copilot CLI marks the shells and hooks it starts with its conversation
// and itself (1.0.121, 2026-12-07); inside such a shell they would tie this
// CLI to that conversation, and COPILOT_SESSION_CWD would pass through
// unchanged. The compaction thresholds would override the ones Unreal sends.
// COPILOT_HOOK_DEPTH stays: it stops hooks from starting each other forever.
// HOME, XDG_CACHE_HOME and COPILOT_HOME stay: they locate the updated CLI and
// its login. COPILOT_GITHUB_TOKEN, GH_TOKEN and GITHUB_TOKEN stay: they bill
// the token owner's Copilot seat.
var droppedEnvironment = struct {
	names    map[string]bool
	prefixes []string
}{
	names: map[string]bool{
		"COPILOT_PROVIDERS_CONFIG": true, "COPILOT_OFFLINE": true,
		"COPILOT_ALLOW_ALL": true, "COPILOT_ASSISTED_APPROVAL": true,
		"COPILOT_MODEL": true, "COPILOT_AGENT_MODEL": true, "COPILOT_AUTO_TIER": true,
		"COPILOT_AGENT_SESSION_ID": true, "COPILOT_SESSION_CWD": true,
		"COPILOT_CLI": true, "COPILOT_CLI_BINARY_VERSION": true, "COPILOT_CLI_PATH": true, "COPILOT_CLI_RESOLVED_DIST_DIR": true,
		"COPILOT_PROJECT_DIR": true, "COPILOT_PLUGIN_ROOT": true, "COPILOT_PLUGIN_DATA": true, "COPILOT_HOOK_DIR": true,
		"COPILOT_TRACEPARENT": true, "COPILOT_TRACESTATE": true,
		"COPILOT_BACKGROUND_COMPACTION_THRESHOLD": true, "COPILOT_BUFFER_EXHAUSTION_THRESHOLD": true,
		subagentSocketEnv: true, subagentSessionEnv: true,
	},
	prefixes: []string{"COPILOT_PROVIDER_"},
}

// environment passes the Host's environment to the CLI minus
// droppedEnvironment.
func environment(env []string) []string {
	var out []string
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if !droppedVariable(key) {
			out = append(out, kv)
		}
	}
	return out
}

func droppedVariable(key string) bool {
	if droppedEnvironment.names[key] {
		return true
	}
	for _, prefix := range droppedEnvironment.prefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// How long stopping waits at each step. runtime.shutdown took 0.6–3.8 s in
// the 2026-12-07 records; closing stdin also ends the CLI, so the shutdown
// wait stays short and the exit wait covers the rest.
const (
	defaultShutdownWait = 2 * time.Second
	defaultExitGrace    = 5 * time.Second
)

// launch describes one CLI process.
type launch struct {
	binary  string   // absolute path of the copilot CLI
	dir     string   // working directory
	env     []string // already filtered with environment
	handler handler
	// Zero means the defaults; tests shorten them.
	shutdownWait, exitGrace time.Duration
}

// process is one running CLI that answered connect with protocol 4.
type process struct {
	cmd     *exec.Cmd
	stdin   io.Closer
	stdout  *os.File // conn reads it to EOF
	conn    *conn
	stderr  *tail
	version string // the CLI's own version, from connect
	cancel  context.CancelFunc

	shutdownWait, exitGrace time.Duration
	exited                  chan struct{} // closed when Wait returns
	stopOnce                sync.Once
}

// start runs the CLI in its own process group and checks its protocol. On
// failure the process has already been stopped.
func start(ctx context.Context, l launch) (*process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(l.binary) {
		return nil, &Error{Code: "cli_missing", Message: "the copilot CLI path must be absolute"}
	}
	// The process outlives ctx: stopping it is its own bounded sequence.
	processCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	cmd := exec.CommandContext(processCtx, l.binary, launchArgs...)
	cmd.Dir, cmd.Env = l.dir, l.env
	isolate(cmd)
	// Wait closes a StdoutPipe as soon as the CLI exits, before conn has
	// necessarily read the last frames; conn owns this read end instead, as
	// the SDK's does.
	stdout, childStdout, err := os.Pipe()
	if err != nil {
		cancel()
		return nil, &Error{Code: "subprocess_failure", Message: err.Error()}
	}
	cmd.Stdout = childStdout
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_, _ = stdout.Close(), childStdout.Close()
		cancel()
		return nil, &Error{Code: "subprocess_failure", Message: err.Error()}
	}
	stderr := &tail{}
	cmd.Stderr = stderr
	err = cmd.Start()
	_ = childStdout.Close() // the CLI has its own copy
	if err != nil {
		_ = stdout.Close()
		cancel()
		return nil, &Error{Code: "cli_missing", Message: err.Error()}
	}
	p := &process{cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr, cancel: cancel, shutdownWait: l.shutdownWait, exitGrace: l.exitGrace, exited: make(chan struct{})}
	if p.shutdownWait <= 0 {
		p.shutdownWait = defaultShutdownWait
	}
	if p.exitGrace <= 0 {
		p.exitGrace = defaultExitGrace
	}
	go func() { _ = cmd.Wait(); close(p.exited) }()
	p.conn = newConn(stdout, stdin, l.handler)
	var connected connectResult
	if err := p.conn.call(ctx, methodConnect, defaultConnectParams(), &connected); err != nil {
		p.stop(false)
		return nil, p.startFailure(ctx, err)
	}
	p.version = connected.Version
	if connected.ProtocolVersion != protocolVersion {
		p.stop(true)
		return nil, &Error{Code: "protocol_mismatch", Message: fmt.Sprintf("Copilot CLI %s speaks protocol %g; Unreal needs protocol %d: run `copilot update`", displayVersion(connected.Version), connected.ProtocolVersion, protocolVersion)}
	}
	return p, nil
}

func (p *process) startFailure(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	var failure *rpcError
	if errors.As(err, &failure) && failure.Code == codeMethodNotFound {
		// A CLI older than protocol 4 may lack connect (the SDK then pings).
		return &Error{Code: "protocol_mismatch", Message: fmt.Sprintf("this Copilot CLI has no connect method; Unreal needs protocol %d: run `copilot update`", protocolVersion)}
	}
	message := lastLine(p.stderr.String())
	if message == "" {
		message = err.Error()
	}
	return &Error{Code: "subprocess_failure", Message: message}
}

func displayVersion(v string) string {
	if v == "" {
		return "(unknown version)"
	}
	return v
}

// call sends one request to the CLI.
func (p *process) call(ctx context.Context, method string, params, result any) error {
	return p.conn.call(ctx, method, params, result)
}

// close stops the CLI: runtime.shutdown, then stdin closed, then SIGTERM to
// its process group, then SIGKILL, each step bounded. It returns once the CLI
// has exited, its output has been read and every answer to its requests has
// returned, so no handler call follows it. It is safe to call more than once
// and from more than one goroutine. It can take shutdownWait plus the CLI's
// exit time (about 0.5–4 s in the 2026-12-07 records).
func (p *process) close() { p.stop(true) }

func (p *process) stop(graceful bool) {
	p.stopOnce.Do(func() {
		if graceful {
			select {
			case <-p.exited:
			case <-p.conn.closed():
			default:
				ctx, cancel := context.WithTimeout(context.Background(), p.shutdownWait)
				_ = p.conn.call(ctx, methodShutdown, nil, nil)
				cancel()
			}
		}
		// The CLI finishes its cleanup after stdin ends (the SDK says so of
		// telemetry); a stuck one is stopped, then killed with everything it
		// started.
		_ = p.stdin.Close()
		if !p.awaitExit() {
			p.cancel() // SIGTERM to the process group
			if !p.awaitExit() {
				killGroup(p.cmd)
				<-p.exited
			}
		}
		// Read what the CLI wrote before it exited. A process that left its
		// group could still hold stdout open, so this wait is bounded too.
		timer := time.NewTimer(p.exitGrace)
		select {
		case <-p.conn.closed():
		case <-timer.C:
		}
		timer.Stop()
		_ = p.stdout.Close()
		p.conn.wait()
		p.cancel()
	})
}

// awaitExit waits up to exitGrace for the CLI to exit.
func (p *process) awaitExit() bool {
	timer := time.NewTimer(p.exitGrace)
	defer timer.Stop()
	select {
	case <-p.exited:
		return true
	case <-timer.C:
		return false
	}
}

// done is closed when the CLI has exited.
func (p *process) done() <-chan struct{} { return p.exited }

// stderrLine is the last meaningful line the CLI wrote to stderr.
func (p *process) stderrLine() string { return lastLine(p.stderr.String()) }

// tail keeps the end of the CLI's stderr for failure messages.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if len(t.buf) > 16<<10 {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-8<<10:]...)
	}
	return len(b), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

var _ io.Writer = (*tail)(nil)

func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" && !strings.HasPrefix(line, "Warning:") {
			return clip(line, 500)
		}
	}
	return ""
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
