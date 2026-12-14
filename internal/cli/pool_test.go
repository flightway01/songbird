package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flightway01/songbird/internal/audit"
	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/pool/agent"
	"github.com/flightway01/songbird/internal/pool/coord"
	"github.com/flightway01/songbird/internal/store"
)

func prun(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := Run(context.Background(), args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestPoolCommands(t *testing.T) {
	dir := t.TempDir()
	port, err := agent.FreePort(18300, 18339)
	if err != nil {
		t.Fatal(err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	cfgPath := filepath.Join(dir, "songbird.yaml")
	os.WriteFile(cfgPath, []byte(fmt.Sprintf(`
data_dir: ./data
pool: {enabled: true, listen: "%s"}
backends:
  - {id: pool, kind: pool, where: own, models: [m1]}
`, addr)), 0o600)
	model := filepath.Join(dir, "m.gguf")
	os.WriteFile(model, []byte("not really a model"), 0o600)

	if code, out, errs := prun(t, "models", "add", model, "--name", "m1", "--config", cfgPath); code != 0 || !strings.Contains(out, "sha256") {
		t.Fatalf("models add: %d %q %q", code, out, errs)
	}
	if code, out, _ := prun(t, "models", "list", "--config", cfgPath); code != 0 || !strings.Contains(out, "m1") {
		t.Fatalf("models list: %d %q", code, out)
	}
	if code, _, _ := prun(t, "models", "add", model, "--name", "bad name!", "--config", cfgPath); code == 0 {
		t.Error("bad model name accepted")
	}
	linked, _ := filepath.Glob(filepath.Join(dir, "data", "pool", "models", "*"))
	if len(linked) != 1 {
		t.Fatalf("model store = %v", linked)
	}
	a, _ := os.Stat(model)
	b, _ := os.Stat(linked[0])
	if !os.SameFile(a, b) {
		t.Error("model was not linked")
	}

	code, out, errs := prun(t, "machines", "invite", "--name", "box", "--config", cfgPath)
	if code != 0 || !strings.HasPrefix(out, "songbird agent join --coordinator "+addr) {
		t.Fatalf("invite: %d %q %q", code, out, errs)
	}

	cfg, err := config.Load(cfgPath, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenSQLite(context.Background(), cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	al, err := audit.Open(cfg.AuditPath())
	if err != nil {
		t.Fatal(err)
	}
	co, err := coord.Start(context.Background(), coord.Options{Config: cfg.Pool, Store: st, DataDir: cfg.DataDir, Audit: al})
	if err != nil {
		t.Fatal(err)
	}
	defer co.Close()

	joinArgs := append(strings.Fields(strings.TrimSpace(out))[1:], "--data-dir", filepath.Join(dir, "agent"))
	code, jout, jerr := prun(t, joinArgs...)
	if code != 0 || !strings.Contains(jout, "joined as m-") {
		t.Fatalf("join: %d %q %q", code, jout, jerr)
	}
	id := strings.Fields(jout)[2]
	id = strings.TrimSuffix(id, ";")
	if code, out, _ := prun(t, "machines", "list", "--config", cfgPath); code != 0 || !strings.Contains(out, id) || !strings.Contains(out, "pending") {
		t.Fatalf("list: %q", out)
	}
	if code, out, _ := prun(t, "machines", "approve", id, "--config", cfgPath); code != 0 || !strings.Contains(out, "approved") {
		t.Fatalf("approve: %d %q", code, out)
	}
	if code, out, _ := prun(t, "machines", "list", "--json", "--config", cfgPath); code != 0 || !strings.Contains(out, `"approved"`) {
		t.Fatalf("list json: %q", out)
	}
	if code, out, _ := prun(t, "machines", "revoke", id, "--config", cfgPath); code != 0 || !strings.Contains(out, "revoked") {
		t.Fatalf("revoke: %d %q", code, out)
	}
	if code, _, errs := prun(t, "machines", "approve", id, "--config", cfgPath); code == 0 || !strings.Contains(errs, "revoked") {
		t.Errorf("approving a revoked machine: %d %q", code, errs)
	}
	if code, _, _ := prun(t, "machines", "revoke", "m-000000000000", "--config", cfgPath); code != ExitError {
		t.Error("unknown machine")
	}
	if code, _, _ := prun(t, "machines", "revoke", "nonsense", "--config", cfgPath); code != ExitUsage {
		t.Error("bad id")
	}
	// Every pool action is in the audit log, by id and name, and the
	// invite token is not.
	data, _ := os.ReadFile(cfg.AuditPath())
	token := ""
	for i, f := range joinArgs {
		if f == "--token" {
			token = joinArgs[i+1]
		}
	}
	for _, want := range []string{"model.added", "machine.invited", "machine.joined", "machine.approved", "machine.revoked", id} {
		if !strings.Contains(string(data), want) {
			t.Errorf("audit log lacks %s:\n%s", want, data)
		}
	}
	if token == "" || strings.Contains(string(data), token) {
		t.Errorf("token %q in the audit log", token)
	}
	if code, out, _ := prun(t, "audit", "verify", "--config", cfgPath); code != 0 || !strings.Contains(out, "ok: 5 entries") {
		t.Errorf("verify: %d %s", code, out)
	}
	// The same token cannot be used twice.
	joinArgs[len(joinArgs)-1] = filepath.Join(dir, "agent2")
	if code, _, errs := prun(t, joinArgs...); code == 0 || !strings.Contains(errs, "already used") {
		t.Errorf("reused token: %d %q", code, errs)
	}
	for _, args := range [][]string{{"machines"}, {"machines", "nope"}, {"models"}, {"agent"}, {"agent", "join"}, {"agent", "run", "extra"}} {
		if code, _, _ := prun(t, args...); code != ExitUsage {
			t.Errorf("%v: code %d", args, code)
		}
	}
	// agent run without a joined data directory fails cleanly.
	if code, _, errs := prun(t, "agent", "run", "--data-dir", filepath.Join(dir, "nope"), "--engine", "/bin/true"); code != ExitError || !strings.Contains(errs, "not joined") {
		t.Errorf("run unjoined: %d %q", code, errs)
	}
}

func TestPoolCommandHelp(t *testing.T) {
	for _, args := range [][]string{
		{"machines", "--help"}, {"machines", "-h"}, {"machines", "help"},
		{"machines", "invite", "--help"}, {"machines", "list", "-h"}, {"machines", "approve", "--help"}, {"machines", "revoke", "--help"},
		{"models", "--help"}, {"models", "add", "--help"}, {"models", "list", "-h"},
		{"agent", "--help"}, {"agent", "join", "--help"}, {"agent", "run", "--help"},
	} {
		code, out, errs := prun(t, args...)
		if code != 0 || !strings.Contains(out, "usage:") || strings.Contains(out+errs, "unknown subcommand") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, errs)
		}
	}
	if code, _, _ := prun(t, "machines", "frobnicate"); code == 0 {
		t.Error("an unknown subcommand exits 0")
	}
}

func TestAgentRunRefusesContextEngineArgs(t *testing.T) {
	for _, a := range []string{"-c", "--ctx-size=4096", "--parallel", "-np"} {
		code, _, errs := prun(t, "agent", "run", "--data-dir", t.TempDir(), "--engine", "/bin/true", "--engine-arg="+a)
		if code != ExitUsage || !strings.Contains(errs, "pool.models[].context") {
			t.Errorf("%s: exit %d, %q", a, code, errs)
		}
	}
}
