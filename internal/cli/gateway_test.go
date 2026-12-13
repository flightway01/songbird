package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func run(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Run(context.Background(), args, &out, &errb)
	return code, out.String(), errb.String()
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "songbird.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const cliConfig = `
data_dir: data
server: {listen: "127.0.0.1:0", shutdown_grace: 1s}
log: {route_record: route.jsonl}
backends:
  - {id: local, kind: openai, base_url: "http://127.0.0.1:1/v1", where: own, models: [m]}
`

func TestConfigCheck(t *testing.T) {
	t.Parallel()
	code, out, _ := run("config", "check", "--config", filepath.Join("..", "..", "songbird.example.yaml"))
	if code != ExitOK || out != "ok\n" {
		t.Errorf("example: %d %q", code, out)
	}
	bad := writeConfig(t, "server: {listen: \"0.0.0.0:80\"}\nbogus: 1\n")
	code, out, errOut := run("config", "check", "--config", bad)
	if code != ExitError || out != "" || !strings.Contains(errOut, "bogus") {
		t.Errorf("bad: %d %q %q", code, out, errOut)
	}
	bad2 := writeConfig(t, "server: {listen: \"0.0.0.0:80\"}\n")
	_, _, errOut = run("config", "check", "--config", bad2)
	if !strings.Contains(errOut, "server.listen") || !strings.Contains(errOut, "backends") || !strings.Contains(errOut, "2 problem(s)") {
		t.Errorf("every problem at once: %q", errOut)
	}
	if code, _, _ := run("config", "check", "--config", filepath.Join(t.TempDir(), "none.yaml")); code != ExitError {
		t.Errorf("missing file: %d", code)
	}
	if code, _, _ := run("config"); code != ExitUsage {
		t.Errorf("no subcommand: %d", code)
	}
	if code, _, _ := run("config", "check", "extra"); code != ExitUsage {
		t.Errorf("extra arg: %d", code)
	}
	if code, _, _ := run("config", "check", "--nope"); code != ExitUsage {
		t.Errorf("bad flag: %d", code)
	}
}

var keyOnly = regexp.MustCompile(`^sb_[a-z2-7]{12}_[a-z2-7]{52}\n$`)

func TestKeysLifecycle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	code, out, errOut := run("keys", "create", "--name", "ci", "--team", "pay", "--repo", "api", "--expires", "90d", "--data-dir", dir)
	if code != ExitOK || !keyOnly.MatchString(out) {
		t.Fatalf("create: %d stdout=%q", code, out)
	}
	key := strings.TrimSpace(out)
	id := key[3:15]
	if !strings.Contains(errOut, id) || strings.Contains(errOut, key[16:]) || strings.Count(errOut, "\n") != 1 {
		t.Errorf("create note: %q", errOut)
	}

	code, out, _ = run("keys", "list", "--data-dir", dir)
	if code != ExitOK || !strings.Contains(out, id) || !strings.Contains(out, "active") || strings.Contains(out, key[16:]) {
		t.Errorf("list: %d %q", code, out)
	}
	code, out, _ = run("keys", "list", "--json", "--data-dir", dir)
	var list []map[string]any
	if err := json.Unmarshal([]byte(out), &list); err != nil || code != ExitOK || len(list) != 1 {
		t.Fatalf("list json: %v %q", err, out)
	}
	if list[0]["id"] != id || list[0]["team"] != "pay" || list[0]["status"] != "active" || strings.Contains(out, key[16:]) {
		t.Errorf("list json: %v", list[0])
	}
	if _, ok := list[0]["expires"]; !ok {
		t.Error("expiry missing")
	}

	if code, _, errOut := run("keys", "revoke", key, "--data-dir", dir); code != ExitUsage || !strings.Contains(errOut, "not the whole key") {
		t.Errorf("revoke with full key: %d %q", code, errOut)
	}
	if code, _, _ := run("keys", "revoke", "--data-dir", dir, strings.Repeat("a", 12)); code != ExitError {
		t.Errorf("revoke unknown: %d", code)
	}
	if code, _, _ := run("keys", "revoke", "--data-dir", dir, "BAD"); code != ExitUsage {
		t.Errorf("revoke bad id: %d", code)
	}
	if code, out, _ := run("keys", "revoke", id, "--data-dir", dir); code != ExitOK || !strings.Contains(out, "revoked "+id) {
		t.Errorf("revoke: %d %q", code, out)
	}
	if _, out, _ := run("keys", "list", "--data-dir", dir); !strings.Contains(out, "revoked") {
		t.Errorf("list after revoke: %q", out)
	}
}

func TestKeysUsageAndConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"keys"},
		{"keys", "nope"},
		{"keys", "create", "--data-dir", dir},
		{"keys", "create", "--name", "x", "--expires", "soon", "--data-dir", dir},
		{"keys", "revoke", "--data-dir", dir},
		{"keys", "list", "extra", "--data-dir", dir},
		{"keys", "list", "--data-dir", dir, "--config", "x.yaml"},
		{"keys", "list", "--bogus"},
	} {
		if code, _, _ := run(args...); code != ExitUsage {
			t.Errorf("%v: code %d, want usage", args, code)
		}
	}
	// --config uses the file's data_dir, relative to the file.
	cfg := writeConfig(t, cliConfig)
	if code, out, _ := run("keys", "create", "--name", "x", "--config", cfg); code != ExitOK || !keyOnly.MatchString(out) {
		t.Errorf("create via config: %d %q", code, out)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(cfg), "data", "songbird.db")); err != nil {
		t.Errorf("database not in the config's data_dir: %v", err)
	}
	if code, _, _ := run("keys", "list", "--config", writeConfig(t, "bogus: 1\n")); code != ExitError {
		t.Errorf("bad config: %d", code)
	}
	f := filepath.Join(t.TempDir(), "file")
	os.WriteFile(f, nil, 0o600)
	if code, _, _ := run("keys", "list", "--data-dir", filepath.Join(f, "sub")); code != ExitError {
		t.Errorf("unusable data dir: %d", code)
	}
}

func TestServeCommand(t *testing.T) {
	t.Parallel()
	cfg := writeConfig(t, cliConfig)
	ctx, cancel := context.WithCancel(context.Background())
	var out, errb syncBuf
	done := make(chan int, 1)
	go func() { done <- Run(ctx, []string{"serve", "--config", cfg}, &out, &errb) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(errb.String(), "listening") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if code := <-done; code != ExitOK {
		t.Errorf("serve exit %d: %s", code, errb.String())
	}
	if code, _, _ := run("serve", "--config", writeConfig(t, "bogus: 1\n")); code != ExitError {
		t.Errorf("serve bad config: %d", code)
	}
	if code, _, _ := run("serve", "extra"); code != ExitUsage {
		t.Errorf("serve extra arg: %d", code)
	}
	if code, _, _ := run("serve", "-h"); code != ExitOK {
		t.Errorf("serve -h: %d", code)
	}
	busy := writeConfig(t, strings.Replace(cliConfig, `"127.0.0.1:0"`, `"256.1.1.1:1"`, 1))
	if code, _, _ := run("serve", "--config", busy); code != ExitError {
		t.Errorf("serve unusable address: %d", code)
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestKeysRepoLockAndLabels(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if code, _, errOut := run("keys", "create", "--name", "x", "--repo-locked", "--data-dir", dir); code != ExitError || !strings.Contains(errOut, "needs a repo") {
		t.Errorf("locked without repo: %d %q", code, errOut)
	}
	if code, _, _ := run("keys", "create", "--name", "x", "--repo", "api", "--repo-locked", "--data-dir", dir); code != ExitOK {
		t.Fatalf("locked: %d", code)
	}
	for _, bad := range []string{"a\x1b[2Jb", "line\nbreak", strings.Repeat("n", 65)} {
		if code, _, _ := run("keys", "create", "--name", bad, "--data-dir", dir); code != ExitError {
			t.Errorf("name %q accepted: %d", bad, code)
		}
	}
	if code, _, _ := run("keys", "create", "--name", "two words", "--data-dir", dir); code != ExitOK {
		t.Fatal("printable name refused")
	}
	_, out, _ := run("keys", "list", "--data-dir", dir)
	if !strings.Contains(out, "api (locked)") || !strings.Contains(out, `"two words"`) {
		t.Errorf("list: %q", out)
	}
	_, out, _ = run("keys", "list", "--json", "--data-dir", dir)
	if !strings.Contains(out, `"repo_locked": true`) {
		t.Errorf("json list: %q", out)
	}
}

func TestHelpExitsZero(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"--help"}, {"-h"}, {"help"}, {"help", "keys"},
		{"serve", "--help"}, {"config", "--help"}, {"config", "check", "--help"},
		{"keys", "--help"}, {"keys", "-h"}, {"keys", "create", "--help"}, {"keys", "list", "--help"},
		{"keys", "revoke", "--help"}, {"version", "--help"},
	} {
		code, out, errOut := run(args...)
		if code != ExitOK || out+errOut == "" {
			t.Errorf("%v: exit %d, output %q", args, code, out+errOut)
		}
	}
}
