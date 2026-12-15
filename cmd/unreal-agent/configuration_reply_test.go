package main

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (c serveConfiguration) marshalForTest() (string, error) {
	data, err := json.Marshal(c)
	return string(data), err
}

// ReplyPath is a known runtime.json member: absent and false keep the path
// off, true turns it on, and none of them fail startup as an unknown member.
func TestRuntimeConfigurationReplyPath(t *testing.T) {
	for _, test := range []struct {
		name string
		raw  string
		want bool
	}{
		{name: "absent", raw: `{}`, want: false},
		{name: "false", raw: `{"ReplyPath":false}`, want: false},
		{name: "true", raw: `{"ReplyPath":true}`, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runtime.json")
			if err := os.WriteFile(path, []byte(test.raw), 0600); err != nil {
				t.Fatal(err)
			}
			config, err := readServeConfiguration(path)
			if err != nil {
				t.Fatal(err)
			}
			if config.ReplyPath != test.want {
				t.Fatalf("ReplyPath = %v, want %v", config.ReplyPath, test.want)
			}
		})
	}
	// The zero value stays out of a rewritten configuration.
	config := serveConfiguration{}
	encoded, err := config.marshalForTest()
	if err != nil || strings.Contains(encoded, "ReplyPath") {
		t.Fatalf("zero ReplyPath serialized: %q (%v)", encoded, err)
	}
	config.ReplyPath = true
	encoded, err = config.marshalForTest()
	if err != nil || !strings.Contains(encoded, `"ReplyPath":true`) {
		t.Fatalf("true ReplyPath not serialized: %q (%v)", encoded, err)
	}
}
