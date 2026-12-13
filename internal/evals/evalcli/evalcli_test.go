package evalcli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func gitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for p, c := range files {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "x"}} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
}

const src = `export function clamp(x, lo, hi) {
  if (x < lo) {
    return lo;
  }
  return x > hi ? hi : x;
}

export function double(x) {
  const y = x;
  const z = y + y;
  return z;
}
`

const testSrc = `import { test } from 'node:test';
import assert from 'node:assert/strict';
import { clamp, double } from '../src/m.mjs';
test('clamp', () => { assert.equal(clamp(5, 0, 3), 3); assert.equal(clamp(-1, 0, 3), 0); assert.equal(clamp(0, 0, 3), 0); assert.equal(clamp(3, 0, 3), 3); });
test('double', () => { assert.equal(double(2), 4); });
`

func run(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := Run(context.Background(), args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestEndToEnd(t *testing.T) {
	for _, tool := range []string{"git", "node"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not found")
		}
	}
	repo := gitRepo(t, map[string]string{
		"src/m.mjs": src, "test/m.test.mjs": testSrc, "package.json": `{"type":"module"}`,
	})
	// A fake model: it answers build and verify tasks with the right clamp
	// and a wrong double, and research with A.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model     string                     `json:"model"`
			MaxTokens int                        `json:"max_tokens"`
			Messages  []struct{ Content string } `json:"messages"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		prompt := req.Messages[len(req.Messages)-1].Content
		reply := "ANSWER: A"
		switch {
		case strings.Contains(prompt, "`clamp`"):
			reply = "```js\nexport function clamp(x, lo, hi) {\n  return Math.min(hi, Math.max(lo, x));\n}\n```"
		case strings.Contains(prompt, "`double`"):
			reply = "```js\nfunction double(x) {\n  return x;\n}\n```"
		}
		finish := "stop"
		if req.Model == "local/cut" {
			// A model that thinks out loud until the limit stops it.
			reply, finish = "Let me consider each option carefully. First", "length"
			if req.MaxTokens != 77 {
				reply = "per-model max_tokens was not used"
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":%q}],"usage":{"prompt_tokens":5,"completion_tokens":7}}`, reply, finish)
	}))
	defer srv.Close()

	dir := t.TempDir()
	// Run from the config's directory and name it by a relative path, with
	// a relative data_dir: both must resolve to absolute paths.
	t.Chdir(dir)
	cfg := "evals.yaml"
	unsafe := runtime.GOOS != "darwin" || os.Getenv("SONGBIRD_IN_SANDBOX") != ""
	writeFile(t, cfg, fmt.Sprintf(`
data_dir: ./data
repos:
  - {name: fixture, path: %q, lang: node}
endpoints:
  - {id: fake, base_url: %q}
models:
  - {name: tiny, endpoint: fake, call: local/tiny, where: own}
  - {name: cut, endpoint: fake, call: local/cut, where: own, max_tokens: 77}
frontier: {backend: frontier, model: big}
bars: {pass_rate: 0.8, lower_bound: 0.1, min_tasks: 1, mode: oneshot}
held_back_percent: 0
`, repo, srv.URL+"/v1"))
	gw := filepath.Join(dir, "gateway.yaml")
	writeFile(t, gw, `
data_dir: gwdata
backends:
  - {id: local, kind: openai, base_url: "http://127.0.0.1:1/v1", where: own, models: [tiny, cut]}
  - {id: frontier, kind: openai, base_url: "http://127.0.0.1:2/v1", where: frontier, models: [big]}
routing:
  rules:
    - {name: default, match: {model: songbird}, targets: [{backend: local, model: tiny}, {backend: frontier, model: big}], fallback: unavailable}
`)
	sb := []string{}
	if unsafe {
		sb = []string{"--unsafe-no-sandbox"}
	}
	code, out, errs := run(t, append([]string{"build", "--config", cfg}, sb...)...)
	if code != 0 || !strings.Contains(out, "build    kept   2") {
		t.Fatalf("build: %d\n%s\n%s", code, out, errs)
	}
	code, out, errs = run(t, append([]string{"selfcheck", "--config", cfg}, sb...)...)
	if code != 0 || strings.Contains(out, "PROBLEM") {
		t.Fatalf("selfcheck: %d\n%s\n%s", code, out, errs)
	}
	code, out, errs = run(t, append([]string{"run", "--config", cfg, "--model", "tiny", "--kind", "build"}, sb...)...)
	if code != 0 || !strings.Contains(out, "fixture      build     tiny       oneshot     2      1") {
		t.Fatalf("run: %d\n%s\n%s", code, out, errs)
	}
	if strings.Contains(errs, "Math.min") {
		t.Fatal("a model reply leaked into the log")
	}
	// Answers cut off by the output limit are counted apart and warned about.
	code, out, errs = run(t, append([]string{"run", "--config", cfg, "--model", "cut", "--kind", "build"}, sb...)...)
	if code != 0 || !strings.Contains(out, "cut-off") || !strings.Contains(errs, "were cut off by the output or context limit (max_tokens 77)") {
		t.Fatalf("cut-off run: %d\n%s\n%s", code, out, errs)
	}
	code, out, _ = run(t, "scores", "--config", cfg)
	if code != 0 || !strings.Contains(out, "50%") {
		t.Fatalf("scores: %d\n%s", code, out)
	}
	code, out, errs = run(t, "table", "--config", cfg, "--gateway-config", gw)
	if code != 0 || !strings.Contains(out, "the gateway's table loader accepts it") ||
		!strings.Contains(out, "no local model passed: best was tiny at 1 of 2 build tasks") {
		t.Fatalf("table: %d\n%s\n%s", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "routing-table.json")); err != nil {
		t.Fatal(err)
	}
	// Usage errors.
	if code, _, _ := run(t, "nope"); code != exitUsage {
		t.Fatal("unknown subcommand")
	}
	if code, _, _ := run(t, "run", "--config", cfg, "--model", "missing"); code != exitUsage {
		t.Fatal("unknown model")
	}
	if code, out, _ := run(t, "help"); code != 0 || !strings.Contains(out, "selfcheck") {
		t.Fatal("help")
	}
}

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// eval compare against a fake gateway: build goes to the frontier target
// (run once, counted for both arms), verify to a local model that gets
// double wrong; the frontier arm answers everything right.
func TestCompare(t *testing.T) {
	for _, tool := range []string{"git", "node"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not found")
		}
	}
	repo := gitRepo(t, map[string]string{
		"src/m.mjs": src, "test/m.test.mjs": testSrc, "package.json": `{"type":"module"}`,
	})
	var mu sync.Mutex
	calls := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string                     `json:"model"`
			Messages []struct{ Content string } `json:"messages"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		prompt := req.Messages[len(req.Messages)-1].Content
		backend, mdl := "frontier", "big"
		if req.Model == "songbird" && r.Header.Get("x-songbird-task") == "verify" {
			backend, mdl = "local", "tiny"
		}
		if req.Model == "songbird" && r.Header.Get("x-songbird-repo") != "fixture" {
			http.Error(w, "no repo hint", 400)
			return
		}
		mu.Lock()
		calls[req.Model+" -> "+backend]++
		mu.Unlock()
		reply := "```js\nexport function clamp(x, lo, hi) {\n  return Math.min(hi, Math.max(lo, x));\n}\n```"
		if strings.Contains(prompt, "`double`") {
			reply = "```js\nfunction double(x) {\n  return x + x;\n}\n```"
			if backend == "local" {
				reply = "```js\nfunction double(x) {\n  return x;\n}\n```"
			}
		}
		w.Header().Set("x-songbird-backend", backend)
		w.Header().Set("x-songbird-model", mdl)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":500}}`, reply)
	}))
	defer srv.Close()
	dir := t.TempDir()
	t.Chdir(dir)
	unsafe := runtime.GOOS != "darwin" || os.Getenv("SONGBIRD_IN_SANDBOX") != ""
	writeFile(t, "evals.yaml", fmt.Sprintf(`
data_dir: ./data
repos:
  - {name: fixture, path: %q, lang: node}
endpoints:
  - {id: gateway, base_url: %q}
models:
  - {name: tiny, endpoint: gateway, call: local/tiny, where: own}
frontier: {backend: frontier, model: big}
held_back_percent: 90
bars: {mode: oneshot}
`, repo, srv.URL+"/v1"))
	writeFile(t, "gateway.yaml", `
data_dir: gwdata
backends:
  - {id: local, kind: openai, base_url: "http://127.0.0.1:1/v1", where: own, models: [tiny]}
  - id: frontier
    kind: openai
    base_url: "http://127.0.0.1:2/v1"
    where: frontier
    models: [big]
    prices: {big: {input_per_mtok: 2, output_per_mtok: 10}}
routing:
  rules:
    - {name: default, match: {model: songbird}, targets: [{backend: local, model: tiny}, {backend: frontier, model: big}], fallback: unavailable}
`)
	sb := []string{}
	if unsafe {
		sb = []string{"--unsafe-no-sandbox"}
	}
	if code, out, errs := run(t, append([]string{"build", "--config", "evals.yaml"}, sb...)...); code != 0 {
		t.Fatalf("build: %d\n%s\n%s", code, out, errs)
	}
	// The split is a hash of the commit, which differs per run: hold every
	// task back so the counts below are fixed.
	files, _ := filepath.Glob(filepath.Join(dir, "data", "repos", "fixture", "*", "tasks.jsonl"))
	if len(files) != 1 {
		t.Fatalf("tasks files: %v", files)
	}
	data, _ := os.ReadFile(files[0])
	writeFile(t, files[0], strings.ReplaceAll(string(data), `"set":"tuning"`, `"set":"held"`))
	if code, _, _ := run(t, "compare", "--config", "evals.yaml"); code != exitUsage {
		t.Fatal("compare without --gateway-config")
	}
	args := append([]string{"compare", "--config", "evals.yaml", "--gateway-config", "gateway.yaml", "--out", "cmp.json"}, sb...)
	code, out, errs := run(t, args...)
	if code != 0 {
		t.Fatalf("compare: %d\n%s\n%s", code, out, errs)
	}
	// 2 build tasks routed to the frontier target: run once. Verify tasks
	// went to the local model, so the frontier arm asked for each again.
	mu.Lock()
	if calls["frontier/big -> frontier"] == 0 || calls["songbird -> frontier"] != 2 {
		t.Errorf("calls: %v", calls)
	}
	nf := calls["frontier/big -> frontier"]
	mu.Unlock()
	var rep struct {
		Commits map[string]string
		Overall struct {
			Tasks        int
			RunOnce      int     `json:"run_once"`
			FrontierOnly int     `json:"frontier_only"`
			OwnShare     float64 `json:"own_share"`
			Saving       float64
			Routed       struct{ Cost float64 }
			Frontier     struct{ Cost float64 }
		}
		Method string `json:"difference_method"`
	}
	data, _ = os.ReadFile("cmp.json")
	if err := json.Unmarshal(data, &rep); err != nil {
		t.Fatal(err)
	}
	o := rep.Overall
	if o.Tasks != 2+nf || o.RunOnce != 2 || o.FrontierOnly != 1 || o.Saving <= 0 || o.Routed.Cost >= o.Frontier.Cost ||
		rep.Commits["fixture"] == "" || !strings.Contains(rep.Method, "Newcombe") {
		t.Errorf("report: %+v\n%s", rep, out)
	}
	if !strings.Contains(out, "overall") || !strings.Contains(out, "run once and counted for both arms") {
		t.Errorf("table:\n%s", out)
	}
	if strings.Contains(errs, "Math.min") {
		t.Fatal("a model reply leaked into the log")
	}
	// Resumable: a second run asks nothing again.
	mu.Lock()
	before := calls["frontier/big -> frontier"] + calls["songbird -> frontier"] + calls["songbird -> local"]
	mu.Unlock()
	if code, _, errs := run(t, args...); code != 0 {
		t.Fatalf("again: %s", errs)
	}
	mu.Lock()
	after := calls["frontier/big -> frontier"] + calls["songbird -> frontier"] + calls["songbird -> local"]
	mu.Unlock()
	if after != before {
		t.Errorf("resume asked again: %d -> %d", before, after)
	}
}
