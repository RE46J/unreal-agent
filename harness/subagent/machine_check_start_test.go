package subagent_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	sub "github.com/unreallabsai/unreal-agent/harness/subagent"
)

func gitWork(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// TestChildStartRecordsWorkRootOnlyWithMachineCheck covers the handle a parent
// keeps: a child started with a machine check carries the state of the work
// root as it was before its process started.
func TestChildStartRecordsWorkRootOnlyWithMachineCheck(t *testing.T) {
	for _, withCheck := range []bool{true, false} {
		name := "without machine check"
		if withCheck {
			name = "with machine check"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			gitWork(t, dir, "init", "-q")
			if err := os.WriteFile(dir+"/tracked.txt", []byte("committed\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			gitWork(t, dir, "add", "tracked.txt")
			gitWork(t, dir, "commit", "-q", "-m", "initial")
			head := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
			if err := os.WriteFile(dir+"/dirty.txt", []byte("dirty\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			dirtyHash := strings.TrimSpace(gitOutput(t, dir, "hash-object", "--no-filters", "dirty.txt"))

			brief := map[string]any{"title": "record"}
			if withCheck {
				brief["machine_check"] = map[string]string{"command": "true", "paths": "**"}
			}
			h, s := gitCheckParent(t, dir, brief)
			op := awaitChild(t, s, true)
			handle, err := sub.DecodeHandle(op)
			if err != nil {
				t.Fatal(err)
			}
			if !withCheck {
				if handle.CheckStart != nil {
					t.Fatalf("check start recorded without a machine check: %+v", handle.CheckStart)
				}
				if err := h.Close(); err != nil {
					t.Fatal(err)
				}
				return
			}
			start := handle.CheckStart
			if start == nil || start.Error != "" || start.Head != head || start.Files["dirty.txt"] != dirtyHash {
				t.Fatalf("check start = %+v, want head %s and dirty %s", start, head, dirtyHash)
			}
			if err := h.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return string(out)
}

func gitCheckParent(t *testing.T, dir string, brief map[string]any) (*host.Host, *host.Session) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	templates := map[string]sub.Template{"default": {Workspace: dir, Runtime: jsontext.Value(`{"provider":"fake","profile":"v1"}`), Policy: permission.Config{Tools: []string{"SendParent", "Finish"}, ReadRoots: []string{dir}, WriteRoots: []string{dir}}}}
	model := adapter(func(_ context.Context, r llm.Request, _ llm.RequestOptions) (llm.Response, error) {
		for _, item := range r.Input {
			if item.Type == llm.ItemToolCall && item.Data.(llm.ToolCall).Name == "SubagentStart" {
				return llm.Response{}, nil
			}
		}
		data, _ := json.Marshal(map[string]any{"template": "default", "task": "finish", "brief": brief})
		return response("SubagentStart", string(data)), nil
	})
	config := sub.Config{Directory: dir, Binary: binary, Arguments: []string{"-test.run=^TestChildServerHelper$"}, Environment: append(os.Environ(), "UNREAL_SUBAGENT_HELPER=1"), Templates: templates}
	h, err := host.New(t.Context(), host.Config{Directory: dir, Build: factory(config, model)})
	if err != nil {
		t.Fatal(err)
	}
	text, _ := json.Marshal("start")
	s, err := h.Open(t.Context(), host.Options{Mode: host.Create, ID: "parent", Policy: permission.Unrestricted(), Initial: []inbox.Input{{ID: "initial", Kind: inbox.InputExternal, Payload: text}}})
	if err != nil {
		h.Close()
		t.Fatal(err)
	}
	return h, s
}
