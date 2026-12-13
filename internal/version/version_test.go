package version

import (
	"bytes"
	"encoding/json"
	"runtime"
	"strings"
	"testing"
)

func TestGetDefaults(t *testing.T) {
	t.Parallel()
	got := Get()
	if got.Version != "dev" || got.Commit != "unknown" || got.Date != "unknown" {
		t.Errorf("unexpected defaults: %+v", got)
	}
	if got.GoVersion != runtime.Version() || got.OS != runtime.GOOS || got.Arch != runtime.GOARCH {
		t.Errorf("runtime fields not filled: %+v", got)
	}
}

func TestWrite(t *testing.T) {
	t.Parallel()
	info := Info{Version: "v1.2.3", Commit: "abc1234", Date: "2026-01-02T03:04:05Z", GoVersion: "go1.27", OS: "linux", Arch: "amd64"}

	tests := []struct {
		name   string
		asJSON bool
		want   []string
	}{
		{"text", false, []string{"songbird v1.2.3", "commit abc1234", "built 2026-01-02T03:04:05Z", "go1.27", "linux/amd64"}},
		{"json", true, []string{`"version": "v1.2.3"`, `"commit": "abc1234"`, `"go_version": "go1.27"`, `"arch": "amd64"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			if err := info.Write(&buf, tt.asJSON); err != nil {
				t.Fatal(err)
			}
			out := buf.String()
			for _, w := range tt.want {
				if !strings.Contains(out, w) {
					t.Errorf("output %q missing %q", out, w)
				}
			}
			if tt.asJSON {
				var back Info
				if err := json.Unmarshal(buf.Bytes(), &back); err != nil {
					t.Fatalf("invalid JSON: %v", err)
				}
				if back != info {
					t.Errorf("round trip = %+v, want %+v", back, info)
				}
			}
		})
	}
}
