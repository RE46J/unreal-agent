// Package testcopilot builds a native fake Copilot CLI for offline tests. It
// speaks the CLI's protocol 4 over Content-Length framed JSON-RPC on stdio, as
// `copilot --headless --stdio` does, and never uses the network. The production
// adapter still launches the configured binary directly.
package testcopilot

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// Step is one tool call the fake CLI runs itself, as the real CLI does.
type Step struct {
	Tool   string         // the CLI's tool name: view, bash, edit, create
	Input  jsontext.Value // the tool arguments
	Result string         // the text the tool reported
}

type Config struct {
	// Protocol is the connect reply's protocolVersion; zero is 4.
	Protocol int
	// DelayMS stalls the CLI before it answers connect, as a slow start does.
	DelayMS int
	// SignedOut has auth.getStatus report no login, as a fresh install does.
	SignedOut bool
	// Catalog is the models.list result; empty uses DefaultCatalog.
	Catalog jsontext.Value
	// Model is the model assistant.usage names; empty uses the catalog's first.
	Model string
	// QuotaSnapshots is the allowance the final assistant.usage reports.
	QuotaSnapshots jsontext.Value
	// Steps are tool calls the CLI runs before the final text.
	Steps []Step
	// Final is the assistant's closing text.
	Final string
}

// DefaultCatalog is a models.list result with one chat model, the synthetic
// auto model Unreal must never offer, and models Unreal filters out.
const DefaultCatalog = `{"models":[
 {"id":"fake-copilot-1","name":"Fake Copilot 1","vendor":"test","capabilities":{"type":"chat","family":"fake","limits":{"max_prompt_tokens":200000,"max_output_tokens":8000}},"supportedReasoningEfforts":["low","high"],"defaultReasoningEffort":"high"},
 {"id":"fake-copilot-utility","name":"Fake Copilot Utility","vendor":"test","capabilities":{"type":"chat","family":"fake"},"utility":true},
 {"id":"fake-copilot-off","name":"Fake Copilot Off","vendor":"test","capabilities":{"type":"chat","family":"fake"},"policy":{"state":"disabled"}},
 {"id":"auto","name":"Auto","vendor":"test","capabilities":{}}
],"auto":{"defaultTier":"fake-tier","tiers":[{"id":"fake-tier","name":"Fake Tier"}]}}`

// Call is one invocation of the fake CLI.
type Call struct {
	Arguments   []string `json:"arguments"`
	Environment []string `json:"environment"` // names only
	Directory   string   `json:"directory"`
}

// Opening is the model and effort one session.create or session.resume
// carried. The CLI takes them as request parameters rather than launch
// arguments, so a test that checks which model and effort a turn ran on reads
// them here.
type Opening struct {
	Method          string `json:"method"`
	SessionID       string `json:"sessionId"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoningEffort"`
}

// Openings returns the session.create and session.resume requests the fake
// CLI has served so far, in order.
func (f *Fixture) Openings(t testing.TB) []Opening {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.Directory, "openings.jsonl"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	end := bytes.LastIndexByte(b, '\n')
	if end < 0 {
		return nil
	}
	var out []Opening
	for _, line := range strings.Split(string(b[:end]), "\n") {
		var o Opening
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			t.Fatal(err)
		}
		out = append(out, o)
	}
	return out
}

type Fixture struct {
	Binary    string
	Directory string
}

var buildOnce sync.Once
var executable []byte
var buildErr error

func New(t testing.TB) *Fixture {
	t.Helper()
	buildOnce.Do(func() {
		_, source, _, _ := runtime.Caller(0)
		dir, err := os.MkdirTemp("", "unreal-fake-copilot-build-")
		if err != nil {
			buildErr = err
			return
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "copilot")
		cmd := exec.Command("go", "build", "-o", path, ".")
		cmd.Dir = filepath.Join(filepath.Dir(source), "cmd")
		if out, err := cmd.CombinedOutput(); err != nil {
			buildErr = err
			t.Log(string(out))
			return
		}
		executable, buildErr = os.ReadFile(path)
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	dir := t.TempDir()
	f := &Fixture{Binary: filepath.Join(dir, "copilot"), Directory: dir}
	if err := os.WriteFile(f.Binary, executable, 0700); err != nil {
		t.Fatal(err)
	}
	f.Set(t, Config{})
	return f
}

// Set writes the next fake configuration, as testclaude's Set does.
func (f *Fixture) Set(t testing.TB, c Config) {
	t.Helper()
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.Directory, "fake-next.json")
	if err = os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(path, filepath.Join(f.Directory, "fake.json")); err != nil {
		t.Fatal(err)
	}
}

// Calls returns the invocations recorded so far.
func (f *Fixture) Calls(t testing.TB) []Call {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.Directory, "calls.jsonl"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	end := bytes.LastIndexByte(b, '\n')
	if end < 0 {
		return nil
	}
	var calls []Call
	for _, line := range strings.Split(string(b[:end]), "\n") {
		var c Call
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatal(err)
		}
		calls = append(calls, c)
	}
	return calls
}
