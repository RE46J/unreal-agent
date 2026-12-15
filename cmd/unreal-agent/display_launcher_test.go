package main

import (
	"io"
	"path/filepath"
	"testing"
)

func TestDisplayFileFollowsSubagentModelDirectory(t *testing.T) {
	getenv := func(key string) string {
		if key == "HOME" {
			return "/home/operator"
		}
		return ""
	}
	o, err := parseLaunchOptions(nil, io.Discard, getenv)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(o.displayFile) != filepath.Dir(o.subagentModel) || filepath.Base(o.displayFile) != "display.json" {
		t.Fatalf("display file = %q, subagent model = %q", o.displayFile, o.subagentModel)
	}
	o, err = parseLaunchOptions([]string{"--shared-state-directory", "/operator/shared"}, io.Discard, getenv)
	if err != nil {
		t.Fatal(err)
	}
	if o.displayFile != "/operator/shared/display.json" || o.subagentModel != "/operator/shared/subagent-model.json" {
		t.Fatalf("shared display file = %q, subagent model = %q", o.displayFile, o.subagentModel)
	}
}
