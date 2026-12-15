package subagent

import (
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	runtime "github.com/unreallabsai/unreal-agent/harness/subagent"
)

func startTranslator(t *testing.T) *translator {
	t.Helper()
	extensions, err := Extensions("owner", map[string]runtime.Template{"worker": {Workspace: t.TempDir(), Runtime: []byte(`{}`)}}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, extension := range extensions {
		if extension.Definition.Tool.Name == "SubagentStart" {
			return extension.Translator.(*translator)
		}
	}
	t.Fatal("SubagentStart missing")
	return nil
}

func TestSubagentStartBriefAdvertisesMachineCheck(t *testing.T) {
	extensions, err := Extensions("owner", map[string]runtime.Template{"worker": {Workspace: t.TempDir(), Runtime: []byte(`{}`)}}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, extension := range extensions {
		if extension.Definition.Tool.Name != "SubagentStart" {
			continue
		}
		brief := extension.Definition.Tool.Parameters["properties"].(map[string]any)["brief"].(map[string]any)
		check := brief["properties"].(map[string]any)["machine_check"].(map[string]any)
		if check["type"] != "object" || check["additionalProperties"] != false {
			t.Fatalf("machine_check schema = %v", check)
		}
		properties := check["properties"].(map[string]any)
		if len(properties) != 2 || properties["command"] == nil || properties["paths"] == nil {
			t.Fatalf("machine_check properties = %v", properties)
		}
		required := check["required"].([]string)
		if len(required) != 2 || required[0] != "command" || required[1] != "paths" {
			t.Fatalf("machine_check required = %v", required)
		}
		return
	}
	t.Fatal("SubagentStart missing")
}

func TestSubagentStartBriefCarriesMachineCheck(t *testing.T) {
	tr := startTranslator(t)
	c := &ctx{}
	status := tr.Translate(c, llm.ToolCall{Name: "SubagentStart", Arguments: `{"template":"worker","task":"plan","brief":{"machine_check":{"command":"go test ./...","paths":"a.go, b/**"}}}`})
	if status.Error != "" || len(c.specs) != 1 {
		t.Fatalf("tool call: %+v", status)
	}
	op := operation.Operation{ID: "handle", ToolName: "SubagentStart", Type: c.specs[0].Type, Version: c.specs[0].Version, State: c.specs[0].State, MaxOutputLength: c.specs[0].MaxOutputLength, Status: operation.StatusAwaiting}
	plan, err := runtime.DecodePlan(op)
	if err != nil {
		t.Fatal(err)
	}
	if want := (runtime.MachineCheck{Command: "go test ./...", Paths: "a.go, b/**"}); plan.Brief.MachineCheck != want {
		t.Fatalf("machine check = %+v", plan.Brief.MachineCheck)
	}
	for _, args := range []string{
		`{"template":"worker","task":"plan","brief":{"machine_check":{"command":"go test","paths":"/etc/passwd"}}}`,
		`{"template":"worker","task":"plan","brief":{"machine_check":{"command":"","paths":"a.go"}}}`,
		`{"template":"worker","task":"plan","brief":{"machine_check":{"command":"go test"}}}`,
	} {
		c := &ctx{}
		if status := tr.Translate(c, llm.ToolCall{Name: "SubagentStart", Arguments: args}); status.Error == "" || len(c.specs) != 0 {
			t.Fatalf("invalid machine check %s accepted: %+v", args, status)
		}
	}
	// A brief without a machine check keeps the field empty.
	c = &ctx{}
	if status := tr.Translate(c, llm.ToolCall{Name: "SubagentStart", Arguments: `{"template":"worker","task":"plan","brief":{"title":"t"}}`}); status.Error != "" || len(c.specs) != 1 {
		t.Fatalf("brief without a machine check: %+v", status)
	}
	plan, err = runtime.DecodePlan(operation.Operation{ID: "handle", ToolName: "SubagentStart", Type: c.specs[0].Type, Version: c.specs[0].Version, State: c.specs[0].State, MaxOutputLength: c.specs[0].MaxOutputLength})
	if err != nil || plan.Brief.MachineCheck.Set() {
		t.Fatalf("brief gained a machine check: %+v %v", plan.Brief, err)
	}
}
