package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/audit"
)

// Key actions are audited, with ids and names only.
func TestKeysAreAudited(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	code, out, errOut := run("keys", "create", "--name", "ci-MARKER-NAME", "--team", "MARKER-TEAM", "--data-dir", dir)
	if code != ExitOK {
		t.Fatalf("create: %d %s", code, errOut)
	}
	key := strings.TrimSpace(out)
	id := strings.Split(key, "_")[1]
	if code, _, errOut := run("keys", "revoke", id, "--data-dir", dir); code != ExitOK {
		t.Fatalf("revoke: %s", errOut)
	}
	path := filepath.Join(dir, "audit.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	secret := key[strings.LastIndex(key, "_")+1:]
	if strings.Contains(string(data), secret) || strings.Contains(string(data), key) || strings.Contains(string(data), "MARKER-TEAM") {
		t.Errorf("secret material in the audit log:\n%s", data)
	}
	if !strings.Contains(string(data), `"action":"key.created"`) || !strings.Contains(string(data), `"action":"key.revoked"`) || !strings.Contains(string(data), id) {
		t.Errorf("audit log:\n%s", data)
	}
	code, out, _ = run("audit", "verify", "--file", path)
	if code != ExitOK || !strings.Contains(out, "ok: 2 entries") {
		t.Errorf("verify: %d %s", code, out)
	}
	code, out, _ = run("audit", "list", "--file", path, "--action", "key.revoked", "--since", "1h")
	if code != ExitOK || strings.Count(out, "\n") != 2 || !strings.Contains(out, "key id="+id) || !strings.Contains(out, "os_user:") {
		t.Errorf("list: %d %s", code, out)
	}
	if code, out, _ = run("audit", "list", "--file", path, "--since", time.Now().Add(time.Hour).Format(time.RFC3339)); code != ExitOK || strings.Count(out, "\n") != 1 {
		t.Errorf("list since the future: %d %s", code, out)
	}
	// A changed line is found.
	os.WriteFile(path, []byte(strings.Replace(string(data), id, "aaaaaaaaaaaa", 1)), 0o600)
	if code, out, _ := run("audit", "verify", "--file", path); code != ExitError || !strings.Contains(out, "line 1") {
		t.Errorf("tampered: %d %s", code, out)
	}
}

// With an audit log that cannot be written, admin actions are refused and
// leave nothing behind.
func TestUnauditableActionsAreRefused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	os.WriteFile(path, nil, 0o400)
	code, out, errOut := run("keys", "create", "--name", "x", "--data-dir", dir)
	if code != ExitError || out != "" || !strings.Contains(errOut, "refused") || !strings.Contains(errOut, "audit log cannot be written") {
		t.Errorf("create: %d %q %q", code, out, errOut)
	}
	if _, out, _ := run("keys", "list", "--data-dir", dir); strings.Count(out, "\n") != 1 {
		t.Errorf("a key was created:\n%s", out)
	}
	if code, _, errOut := run("keys", "revoke", "aaaaaaaaaaaa", "--data-dir", dir); code != ExitError || !strings.Contains(errOut, "audit") {
		t.Errorf("revoke: %d %s", code, errOut)
	}
}

func TestAuditUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"audit"}, {"audit", "nope"}, {"audit", "list", "--file", "x", "--action", "bad"}, {"audit", "list", "--file", "x", "--since", "soon"}} {
		if code, _, _ := run(args...); code == ExitOK {
			t.Errorf("%v: exit 0", args)
		}
	}
	for _, args := range [][]string{{"audit", "--help"}, {"audit", "verify", "--help"}, {"audit", "list", "-h"}} {
		if code, out, _ := run(args...); code != ExitOK || !strings.Contains(out, "tamper-evident") {
			t.Errorf("%v: %d", args, code)
		}
	}
}

// The server records its start (with a config hash and a head anchor in
// its log) and its stop; an unwritable audit log stops it from starting.
func TestServeIsAudited(t *testing.T) {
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
		t.Fatalf("serve exit %d: %s", code, errb.String())
	}
	if !strings.Contains(errb.String(), `"msg":"audit log head","seq":1`) {
		t.Errorf("no anchor in the server log:\n%s", errb.String())
	}
	data, _ := os.ReadFile(filepath.Join(filepath.Dir(cfg), "data", "audit.jsonl"))
	if !strings.Contains(string(data), `"action":"server.started"`) || !strings.Contains(string(data), `"action":"server.stopped"`) ||
		!strings.Contains(string(data), `"detail":"effective_config"`) || strings.Contains(string(data), "127.0.0.1") {
		t.Errorf("audit log:\n%s", data)
	}
	blocked := filepath.Join(t.TempDir(), "file")
	os.WriteFile(blocked, nil, 0o600)
	bad := writeConfig(t, strings.Replace(cliConfig, "log: {route_record: route.jsonl}", "log: {route_record: route.jsonl, audit: "+filepath.Join(blocked, "audit.jsonl")+"}", 1))
	if code, _, errOut := run("serve", "--config", bad); code != ExitError || !strings.Contains(errOut, "audit") {
		t.Errorf("unwritable audit: %d %s", code, errOut)
	}
}

func TestReportCommand(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rec := filepath.Join(dir, "route.jsonl")
	os.WriteFile(rec, []byte(`{"time":"2026-12-01T09:00:00Z","team":"pay","backend":"local","where":"own","model":"m","status":200,"total_ms":20,"tokens_in":10,"tokens_out":5}`+"\nbad\n"), 0o600)
	cfg := writeConfig(t, strings.Replace(cliConfig, "route.jsonl", rec, 1))
	code, out, errOut := run("report", "--config", cfg)
	if code != ExitOK || !strings.Contains(out, "Requests: 1") || !strings.Contains(out, "skipped: 1") {
		t.Errorf("config: %d %s %s", code, out, errOut)
	}
	if code, out, _ := run("report", "--file", rec, "--format", "json", "--team", "web"); code != ExitOK || !strings.Contains(out, `"filtered_out": 1`) {
		t.Errorf("json: %d %s", code, out)
	}
	stdoutCfg := writeConfig(t, strings.Replace(cliConfig, "route.jsonl", "stdout", 1))
	if code, _, errOut := run("report", "--config", stdoutCfg); code != ExitUsage || !strings.Contains(errOut, "--file") {
		t.Errorf("stdout record: %d %s", code, errOut)
	}
	for _, args := range [][]string{{"report", "--file", rec, "--format", "xml"}, {"report", "--file", rec, "--since", "soon"}, {"report", "extra"}} {
		if code, _, _ := run(args...); code != ExitUsage {
			t.Errorf("%v: %d", args, code)
		}
	}
	if code, _, _ := run("report", "--file", filepath.Join(dir, "missing")); code != ExitError {
		t.Error("missing file")
	}
	if code, out, _ := run("report", "--help"); code != ExitOK || !strings.Contains(out, "estimate") {
		t.Error("help")
	}
}

// A log written by an earlier version, with actions for machines and model
// files that nothing writes now, still verifies and lists.
func TestEarlierAuditLogVerifies(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l, err := audit.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range append([]string{audit.ServerStarted}, audit.PastActions...) {
		if _, err := l.Append(audit.System(), a, audit.Target{Kind: "machine", ID: "m1", Detail: "approved"}); err != nil {
			t.Fatal(err)
		}
	}
	if code, out, _ := run("audit", "verify", "--file", path); code != ExitOK || !strings.Contains(out, "ok: 7 entries") {
		t.Errorf("verify: %d %s", code, out)
	}
	if code, out, errOut := run("audit", "list", "--file", path, "--action", "machine.joined"); code != ExitOK || strings.Count(out, "\n") != 2 {
		t.Errorf("list: %d %s %s", code, out, errOut)
	}
}
