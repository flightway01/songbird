package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string // substring; "" means stdout must be empty
		wantStderr string // substring; "" means stderr must be empty
	}{
		{"no args prints usage", nil, ExitOK, "Usage: songbird", ""},
		{"--help prints usage", []string{"--help"}, ExitOK, "Commands:", ""},
		{"help prints usage", []string{"help"}, ExitOK, "version", ""},
		{"help for a command", []string{"help", "version"}, ExitOK, "songbird version:", ""},
		{"help for unknown command", []string{"help", "nope"}, ExitUsage, "", `unknown command "nope"`},
		{"unknown command", []string{"nope"}, ExitUsage, "", "Usage: songbird"},
		{"version text", []string{"version"}, ExitOK, "songbird dev (commit unknown", ""},
		{"version json", []string{"version", "--json"}, ExitOK, `"version": "dev"`, ""},
		{"version bad flag", []string{"version", "--bogus"}, ExitUsage, "", "flag provided but not defined"},
		{"version extra arg", []string{"version", "extra"}, ExitUsage, "", "unexpected argument"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := Run(context.Background(), tt.args, &stdout, &stderr)
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			check(t, "stdout", stdout.String(), tt.wantStdout)
			check(t, "stderr", stderr.String(), tt.wantStderr)
		})
	}
}

func check(t *testing.T, stream, got, want string) {
	t.Helper()
	if want == "" {
		if got != "" {
			t.Errorf("%s = %q, want empty", stream, got)
		}
		return
	}
	if !strings.Contains(got, want) {
		t.Errorf("%s = %q, want it to contain %q", stream, got, want)
	}
}

func TestVersionJSONIsValid(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"version", "--json"}, &stdout, &stderr); code != ExitOK {
		t.Fatalf("exit code = %d, stderr = %q", code, stderr.String())
	}
	var m map[string]string
	if err := json.Unmarshal(stdout.Bytes(), &m); err != nil {
		t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
	}
	for _, k := range []string{"version", "commit", "date", "go_version", "os", "arch"} {
		if m[k] == "" {
			t.Errorf("JSON missing %q: %v", k, m)
		}
	}
}

func TestCommandTable(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for _, c := range commands() {
		if c.Name == "" || c.Summary == "" || c.Run == nil {
			t.Errorf("incomplete command: %+v", c)
		}
		if seen[c.Name] {
			t.Errorf("duplicate command %q", c.Name)
		}
		seen[c.Name] = true
	}
}
