package copilotagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func init() {
	fakeScenarios["connect_ok"] = func(f *fakeCLI) int {
		if !f.handshake(protocolVersion) {
			return f.failf("no connect")
		}
		return f.serve(nil)
	}
	fakeScenarios["connect_params"] = func(f *fakeCLI) int {
		m := f.expect(methodConnect)
		if m == nil {
			return f.failf("no connect")
		}
		f.logf("params %s", m.Params)
		f.reply(m, map[string]any{"ok": true, "protocolVersion": protocolVersion, "version": "1.0.121"})
		return f.serve(nil)
	}
	for _, protocol := range []int{3, 5} {
		fakeScenarios[fmt.Sprintf("protocol_%d", protocol)] = func(f *fakeCLI) int {
			f.handshake(protocol)
			return f.serve(nil)
		}
	}
	// An older CLI without connect answers it as an unknown method.
	fakeScenarios["no_connect"] = func(f *fakeCLI) int {
		m := f.expect(methodConnect)
		if m == nil {
			return f.failf("no connect")
		}
		f.fail(m, codeMethodNotFound, "Unhandled method connect")
		return f.serve(nil)
	}
	// stdout ends before stderr says why, as when the runtime fails to load.
	fakeScenarios["exit_before_connect"] = func(f *fakeCLI) int {
		if f.expect(methodConnect) == nil {
			return f.failf("no connect")
		}
		os.Stdout.Close()
		fmt.Fprintln(os.Stderr, "Error: the Copilot runtime failed to start")
		fmt.Fprintln(os.Stderr, "Warning: a later warning is not the reason")
		return 1
	}
	// unanswered_shutdown reads requests without answering them and exits
	// when stdin ends.
	fakeScenarios["unanswered_shutdown"] = func(f *fakeCLI) int {
		if !f.handshake(protocolVersion) {
			return f.failf("no connect")
		}
		for m := f.next(); m != nil; m = f.next() {
			if m.isRequest() {
				f.logf("%s unanswered", m.Method)
			}
		}
		f.logf("eof")
		return 0
	}
}

func TestStartRunsTheHeadlessCLIAndClosesItWithShutdown(t *testing.T) {
	t.Parallel()
	p, files := startFake(t, "connect_ok")
	if p.version != "1.0.121" {
		t.Fatalf("version = %q", p.version)
	}
	p.close()
	if record := files.readRecord(t); !slices.Equal(record.Args, []string{"--headless", "--stdio", "--disable-builtin-mcps"}) {
		t.Fatalf("args = %q", record.Args)
	}
	if got := files.readLog(t); !slices.Equal(got, []string{methodConnect, methodShutdown, "eof"}) {
		t.Fatalf("the CLI saw %q", got)
	}
	select {
	case <-p.done():
	default:
		t.Fatal("close returned before the CLI exited")
	}
	if err := p.call(t.Context(), methodModelsList, nil, nil); !errors.Is(err, errClosed) {
		t.Fatalf("a call after close: %v", err)
	}
}

func TestStartSendsTheSDKConnectParams(t *testing.T) {
	t.Parallel()
	p, files := startFake(t, "connect_params")
	p.close()
	if got := files.readLog(t); len(got) < 2 || got[1] != `params {"supportedTaskKinds":["agent","client","shell"]}` {
		t.Fatalf("the CLI saw %q", got)
	}
}

func TestEnvironmentDropsOverridesAndKeepsTheLogin(t *testing.T) {
	t.Parallel()
	got := environment([]string{
		"PATH=/usr/bin", "HOME=/home/u", "XDG_CACHE_HOME=/home/u/.cache", "COPILOT_HOME=/home/u/.copilot",
		"COPILOT_GITHUB_TOKEN=a", "GH_TOKEN=b", "GITHUB_TOKEN=c", "COPILOT_AUTO_UPDATE=false",
		"COPILOT_PROVIDER_BASE_URL=http://localhost:1", "COPILOT_PROVIDER_API_KEY=k", "COPILOT_PROVIDER_TYPE=openai",
		"COPILOT_PROVIDERS_CONFIG=/p.json", "COPILOT_OFFLINE=true", "COPILOT_ALLOW_ALL=true", "COPILOT_ASSISTED_APPROVAL=1",
		"COPILOT_MODEL=auto", "COPILOT_AGENT_MODEL=fusion", "COPILOT_AUTO_TIER=hydrafusion",
		"UNREAL_AGENT_SOCKET=/tmp/host.sock", "UNREAL_AGENT_SESSION=parent", "LANG=ja_JP.UTF-8",
		// What a Copilot CLI gives the shells and hooks it starts.
		"COPILOT_AGENT_SESSION_ID=s", "COPILOT_SESSION_CWD=/w", "COPILOT_CLI=1", "COPILOT_CLI_BINARY_VERSION=1.0.121",
		"COPILOT_CLI_PATH=/c", "COPILOT_CLI_RESOLVED_DIST_DIR=/d", "COPILOT_PROJECT_DIR=/p", "COPILOT_PLUGIN_ROOT=/r",
		"COPILOT_PLUGIN_DATA=/a", "COPILOT_HOOK_DIR=/h", "COPILOT_TRACEPARENT=t", "COPILOT_TRACESTATE=u",
		"COPILOT_HOOK_DEPTH=1", "GIT_TERMINAL_PROMPT=0",
		"COPILOT_BACKGROUND_COMPACTION_THRESHOLD=0.8", "COPILOT_BUFFER_EXHAUSTION_THRESHOLD=0.95",
	})
	want := []string{
		"PATH=/usr/bin", "HOME=/home/u", "XDG_CACHE_HOME=/home/u/.cache", "COPILOT_HOME=/home/u/.copilot",
		"COPILOT_GITHUB_TOKEN=a", "GH_TOKEN=b", "GITHUB_TOKEN=c", "COPILOT_AUTO_UPDATE=false", "LANG=ja_JP.UTF-8",
		"COPILOT_HOOK_DEPTH=1", "GIT_TERMINAL_PROMPT=0",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("env = %q\nwant %q", got, want)
	}
}

func TestStartPassesTheFilteredEnvironment(t *testing.T) {
	t.Parallel()
	l, files := fakeLaunch(t, "connect_ok", "COPILOT_MODEL=auto", "COPILOT_PROVIDER_BASE_URL=http://localhost:1",
		"UNREAL_AGENT_SOCKET=/tmp/host.sock", "UNREAL_AGENT_SESSION=parent", "COPILOT_HOME=/tmp/copilot-home", "GH_TOKEN=test")
	p, err := start(t.Context(), l)
	if err != nil {
		t.Fatal(err)
	}
	p.close()
	var want []string
	for _, kv := range l.env {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(want, name) {
			want = append(want, name)
		}
	}
	got := files.readRecord(t).Env
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("the CLI got %q\nwant %q", got, want)
	}
	for _, name := range []string{"COPILOT_MODEL", "COPILOT_PROVIDER_BASE_URL", "UNREAL_AGENT_SOCKET", "UNREAL_AGENT_SESSION"} {
		if slices.Contains(got, name) {
			t.Errorf("%s reached the CLI", name)
		}
	}
	for _, name := range []string{"HOME", "COPILOT_HOME", "GH_TOKEN"} {
		if !slices.Contains(got, name) {
			t.Errorf("%s did not reach the CLI", name)
		}
	}
}

func TestStartRejectsOtherProtocolsAndAsksForAnUpdate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		scenario, message string
		log               []string
	}{
		{"protocol_3", "Copilot CLI 1.0.121 speaks protocol 3; Unreal needs protocol 4: run `copilot update`", []string{methodConnect, methodShutdown, "eof"}},
		{"protocol_5", "Copilot CLI 1.0.121 speaks protocol 5; Unreal needs protocol 4: run `copilot update`", []string{methodConnect, methodShutdown, "eof"}},
		{"no_connect", "this Copilot CLI has no connect method; Unreal needs protocol 4: run `copilot update`", []string{methodConnect, "eof"}},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			t.Parallel()
			l, files := fakeLaunch(t, tc.scenario)
			p, err := start(t.Context(), l)
			var failure *Error
			if p != nil || !errors.As(err, &failure) || failure.Code != "protocol_mismatch" || failure.Message != tc.message {
				t.Fatalf("start = %v, %v", p, err)
			}
			// start stopped the CLI before it returned.
			if got := files.readLog(t); !slices.Equal(got, tc.log) {
				t.Fatalf("the CLI saw %q", got)
			}
		})
	}
}

func TestStartReportsAMissingCLI(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	notExecutable := filepath.Join(dir, "copilot")
	if err := os.WriteFile(notExecutable, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, binary := range map[string]string{
		"absent":         filepath.Join(dir, "absent", "copilot"),
		"not executable": notExecutable,
		"relative":       "copilot",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, err := start(t.Context(), launch{binary: binary, dir: dir, env: environment(os.Environ())})
			var failure *Error
			if p != nil || !errors.As(err, &failure) || failure.Code != "cli_missing" {
				t.Fatalf("start = %v, %v", p, err)
			}
		})
	}
}

func TestStartReportsTheLastStderrLineWhenTheCLIExitsBeforeConnect(t *testing.T) {
	t.Parallel()
	l, _ := fakeLaunch(t, "exit_before_connect")
	p, err := start(t.Context(), l)
	var failure *Error
	if p != nil || !errors.As(err, &failure) || failure.Code != "subprocess_failure" || failure.Message != "Error: the Copilot runtime failed to start" {
		t.Fatalf("start = %v, %v", p, err)
	}
}

func TestStartStopsAtAnEndedContext(t *testing.T) {
	t.Parallel()
	l, files := fakeLaunch(t, "connect_ok")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if p, err := start(ctx, l); p != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("start = %v, %v", p, err)
	}
	if _, err := os.Stat(files.record); !os.IsNotExist(err) {
		t.Fatalf("the CLI ran: %v", err)
	}
}

func TestCloseEndsACLIThatDoesNotAnswerShutdown(t *testing.T) {
	t.Parallel()
	l, files := fakeLaunch(t, "unanswered_shutdown")
	l.shutdownWait = 10 * time.Millisecond
	p, err := start(t.Context(), l)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(p.close)
	}
	wg.Wait()
	p.close()
	select {
	case <-p.done():
	default:
		t.Fatal("close returned before the CLI exited")
	}
	if got := files.readLog(t); !slices.Equal(got, []string{methodConnect, methodShutdown + " unanswered", "eof"}) {
		t.Fatalf("the CLI saw %q", got)
	}
}

func TestLastLineSkipsWarningsAndClips(t *testing.T) {
	t.Parallel()
	if got := lastLine("first\n  Error: second  \nWarning: later\n\n"); got != "Error: second" {
		t.Fatalf("lastLine = %q", got)
	}
	if got := lastLine("Warning: only\n"); got != "" {
		t.Fatalf("lastLine of warnings = %q", got)
	}
	long := strings.Repeat("あ", 300) // 900 bytes
	if got := lastLine(long); !strings.HasSuffix(got, "…") || len(got) > 500+len("…") || !strings.HasPrefix(long, strings.TrimSuffix(got, "…")) {
		t.Fatalf("clipped = %q", got)
	}
}
