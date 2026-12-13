package tasks

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/evals/config"
	"github.com/flightway01/songbird/internal/evals/model"
)

// script is a fake tool-calling model: each step returns the next scripted
// reply; it also checks what it was sent.
type script struct {
	t     *testing.T
	steps []func(msgs []model.Message) model.Message
	seen  [][]model.Message
	tools []string
}

func (s *script) ChatTools(_ context.Context, r model.ToolRequest) (model.ToolReply, error) {
	s.seen = append(s.seen, r.Messages)
	s.tools = nil
	for _, tl := range r.Tools {
		s.tools = append(s.tools, tl.Name)
	}
	i := len(s.seen) - 1
	if i >= len(s.steps) {
		i = len(s.steps) - 1 // repeat the last step
	}
	return model.ToolReply{Message: s.steps[i](r.Messages), PromptTokens: 100, CompletionTokens: 10, FinishReason: "stop",
		Total: time.Millisecond}, nil
}

func (s *script) Chat(context.Context, model.Request) (model.Reply, error) { return model.Reply{}, nil }

func callTool(name string, args any) func([]model.Message) model.Message {
	return func([]model.Message) model.Message {
		b, _ := json.Marshal(args)
		tc := model.ToolCall{ID: "c-" + name, Type: "function"}
		tc.Function.Name, tc.Function.Arguments = name, string(b)
		return model.Message{Role: "assistant", ToolCalls: []model.ToolCall{tc}}
	}
}

func say(text string) func([]model.Message) model.Message {
	return func([]model.Message) model.Message { return model.Message{Role: "assistant", Content: text} }
}

// lastTool is the content of the last tool message the model was sent.
func lastTool(msgs []model.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "tool" || msgs[i].Role == "user" {
			return msgs[i].Content
		}
	}
	return ""
}

var loopLim = LoopLimits{Loop: config.Loop{MaxSteps: 8, MaxTokens: 100000, MaxTime: config.Default().Run.Loop.MaxTime}}

func TestLoopMode(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not found")
	}
	e, ts, _ := build(t, "node", map[string]string{
		"package.json":        `{"type":"module"}`,
		"src/stats.mjs":       nodeSrc,
		"test/stats.test.mjs": nodeTest,
	})
	ctx := context.Background()
	var bt, vt, rt Task
	for _, x := range ts {
		switch {
		case x.Kind == "build" && x.Unit.Name == "mean":
			bt = x
		case x.Kind == "verify" && vt.ID == "":
			vt = x
		case x.Kind == "research" && x.LoopPrompt != "" && rt.ID == "":
			rt = x
		}
	}
	if bt.ID == "" || vt.ID == "" || rt.ID == "" {
		t.Fatalf("fixture tasks missing: %v %v %v", bt.ID, vt.ID, rt.ID)
	}
	if strings.Contains(LoopPrompt(bt), "return") || strings.Contains(rt.LoopPrompt, "```") {
		t.Fatal("a loop prompt carries code")
	}
	if _, opts, _ := strings.Cut(rt.LoopPrompt, "Options:"); strings.Contains(opts, ".mjs") {
		t.Errorf("loop options name files: %q", opts)
	}

	// Build: read, a bad call (told once), write the fix, run the tests, done.
	fixed, err := e.Adapter.Splice([]byte(bt.Base), bt.Unit, bt.Original)
	if err != nil {
		t.Fatal(err)
	}
	var testResult string
	s := &script{t: t, steps: []func([]model.Message) model.Message{
		callTool("read_file", map[string]any{"path": bt.Unit.File}),
		callTool("shell", map[string]any{"cmd": "ls"}),
		callTool("write_file", map[string]any{"path": bt.Unit.File, "content": string(fixed)}),
		callTool("run_tests", map[string]any{}),
		func(msgs []model.Message) model.Message { testResult = lastTool(msgs); return say("Done.")(msgs) },
	}}
	lo := e.RunLoop(ctx, bt, s, "m", loopLim, 0, nil, nil)
	if !lo.Passed || lo.Steps != 5 || lo.Tools["read_file"] != 1 || lo.Tools["(bad)"] != 1 || lo.Tools["run_tests"] != 1 ||
		lo.PromptTokens != 500 || !strings.HasPrefix(testResult, "PASS") {
		t.Fatalf("build loop: %+v (tests said %.40q)", lo, testResult)
	}
	if got := lastTool(s.seen[1]); !strings.Contains(got, "TODO") {
		t.Errorf("read_file showed the original, not the stubbed file: %.200q", got)
	}
	if got := lastTool(s.seen[2]); !strings.Contains(got, `no tool named "shell"`) {
		t.Errorf("bad call not explained: %q", got)
	}
	if !strings.Contains(strings.Join(s.tools, ","), "run_tests") {
		t.Errorf("tools offered: %v", s.tools)
	}

	// The model saying it is done is not a pass: the tests decide.
	lo = e.RunLoop(ctx, bt, &script{steps: []func([]model.Message) model.Message{say("All fixed, tests pass.")}}, "m", loopLim, 0, nil, nil)
	if lo.Passed || lo.Reason != ReasonNoEdit {
		t.Errorf("claimed done: %+v", lo)
	}
	// A wrong edit fails on the tests.
	wrong, _ := e.Adapter.Splice([]byte(bt.Base), bt.Unit, "export function mean(xs) {\n  return 7;\n}")
	lo = e.RunLoop(ctx, bt, &script{steps: []func([]model.Message) model.Message{
		callTool("write_file", map[string]any{"path": bt.Unit.File, "content": string(wrong)}), say("done")}}, "m", loopLim, 0, nil, nil)
	if lo.Passed || lo.Reason != "tests-failed" {
		t.Errorf("wrong edit: %+v", lo)
	}
	// Two unusable calls end the attempt.
	lo = e.RunLoop(ctx, bt, &script{steps: []func([]model.Message) model.Message{
		callTool("nope", map[string]any{}), func([]model.Message) model.Message {
			tc := model.ToolCall{ID: "x"}
			tc.Function.Name, tc.Function.Arguments = "read_file", "{not json"
			return model.Message{ToolCalls: []model.ToolCall{tc}}
		}}}, "m", loopLim, 0, nil, nil)
	if lo.Reason != ReasonBadToolCall || !strings.Contains(lo.Detail, "not a JSON object") {
		t.Errorf("bad calls: %+v", lo)
	}
	// A tool call written as text is told once, then fails.
	lo = e.RunLoop(ctx, bt, &script{steps: []func([]model.Message) model.Message{
		say("```json\n{\"name\": \"read_file\", \"parameters\": {\"path\": \"src/stats.mjs\"}}\n```")}}, "m", loopLim, 0, nil, nil)
	if lo.Reason != ReasonBadToolCall || lo.Steps != 2 {
		t.Errorf("text tool call: %+v", lo)
	}
	// Edits are confined to the task's file.
	s = &script{steps: []func([]model.Message) model.Message{
		callTool("write_file", map[string]any{"path": "test/stats.test.mjs", "content": "// gone"}), say("done")}}
	lo = e.RunLoop(ctx, bt, s, "m", loopLim, 0, nil, nil)
	if lo.Passed || !strings.Contains(lastTool(s.seen[1]), "only src/stats.mjs may be changed") {
		t.Errorf("test file edit: %+v %q", lo, lastTool(s.seen[1]))
	}

	// Verify: replace_in_file with the original function fixes it.
	mutated := strings.Split(vt.Base, "\n")
	_ = mutated
	vfix, err := e.Adapter.Splice([]byte(vt.Base), vt.Unit, vt.Original)
	if err != nil {
		t.Fatal(err)
	}
	lo = e.RunLoop(ctx, vt, &script{steps: []func([]model.Message) model.Message{
		callTool("write_file", map[string]any{"path": vt.Unit.File, "content": string(vfix)}), say("done")}}, "m", loopLim, 0, nil, nil)
	if !lo.Passed {
		t.Errorf("verify loop: %+v", lo)
	}

	// Research: search, then answer. The steps run out on a model that never answers.
	s = &script{steps: []func([]model.Message) model.Message{
		callTool("search", map[string]any{"pattern": "sum("}), say("I looked. ANSWER: " + rt.Answer)}}
	lo = e.RunLoop(ctx, rt, s, "m", loopLim, 0, nil, nil)
	if !lo.Passed || lo.Tools["search"] != 1 || !strings.Contains(lastTool(s.seen[1]), "src/stats.mjs:") {
		t.Errorf("research loop: %+v %q", lo, lastTool(s.seen[1]))
	}
	if strings.Contains(strings.Join(s.tools, ","), "write_file") {
		t.Errorf("research offered edit tools: %v", s.tools)
	}
	lo = e.RunLoop(ctx, rt, &script{steps: []func([]model.Message) model.Message{callTool("list_files", map[string]any{})}}, "m", loopLim, 0, nil, nil)
	if lo.Reason != ReasonOutOfSteps || lo.Steps != loopLim.MaxSteps {
		t.Errorf("out of steps: %+v", lo)
	}
	small := loopLim
	small.MaxTokens = 250
	lo = e.RunLoop(ctx, rt, &script{steps: []func([]model.Message) model.Message{callTool("list_files", map[string]any{})}}, "m", small, 0, nil, nil)
	if lo.Reason != ReasonOutOfTokens || lo.Steps != 3 {
		t.Errorf("out of tokens: %+v", lo)
	}

	// Through RunModel: mode, steps and tools are recorded.
	rs, err := RunModel(ctx, []Task{rt}, RunOptions{Model: "m", Call: "m", Client: &script{steps: []func([]model.Message) model.Message{
		callTool("read_file", map[string]any{"path": "src/stats.mjs"}), say("ANSWER: " + rt.Answer)}},
		Mode: config.ModeLoop, Loop: loopLim.Loop, Engines: map[string]*Engine{"fixture": e},
		Out: filepath.Join(e.Layout.Dir, "results", "m.jsonl")})
	if err != nil || len(rs) != 1 || rs[0].Mode != "loop" || rs[0].Steps != 2 || rs[0].Tools["read_file"] != 1 || !rs[0].Passed || rs[0].LoopMs <= 0 && rs[0].LoopMs != 0 {
		t.Errorf("RunModel loop: %v %+v", err, rs)
	}
}

// The file tools stay inside the snapshot: absolute paths, "..", and
// symlinks that leave it are refused; outputs are capped.
func TestToolboxConfinement(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret\n"), 0o600)
	os.MkdirAll(filepath.Join(dir, "src"), 0o700)
	var long strings.Builder
	for i := range 1000 {
		long.WriteString("line needle ")
		long.WriteString(strings.Repeat("x", i%7))
		long.WriteString("\n")
	}
	os.WriteFile(filepath.Join(dir, "src", "a.txt"), []byte(long.String()), 0o600)
	os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "src", "link.txt"))
	os.Symlink(outside, filepath.Join(dir, "out"))
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	tb := &toolbox{root: root}
	ctx := context.Background()
	for _, p := range []string{"/etc/passwd", "../x", "src/../../x", "src/link.txt", "out/secret.txt", `..\x`, "C:/x"} {
		if res, err := tb.call(ctx, "read_file", map[string]any{"path": p}); err == nil || strings.Contains(res, "secret") {
			t.Errorf("read %q: %q %v", p, res, err)
		}
	}
	if res, err := tb.call(ctx, "list_files", map[string]any{"path": "out"}); err == nil && strings.Contains(res, "secret") {
		t.Errorf("listed outside: %q", res)
	}
	res, _ := tb.call(ctx, "search", map[string]any{"pattern": "secret"})
	if res != "no matches" {
		t.Errorf("search followed a link out: %q", res)
	}
	res, _ = tb.call(ctx, "read_file", map[string]any{"path": "src/a.txt"})
	if !strings.Contains(res, "stopped at line 400 of 1001") {
		t.Errorf("read not capped: %.100q", res[len(res)-100:])
	}
	res, _ = tb.call(ctx, "read_file", map[string]any{"path": "src/a.txt", "start_line": 998, "end_line": 999})
	if strings.Count(res, "\n") != 2 || !strings.Contains(res, "  998  ") {
		t.Errorf("range: %q", res)
	}
	res, _ = tb.call(ctx, "search", map[string]any{"pattern": "needle"})
	if !strings.Contains(res, "(920 more matches not shown") {
		t.Errorf("search not capped: %.80q", res[len(res)-80:])
	}
	if res, _ := tb.call(ctx, "search", map[string]any{"pattern": "xxxxxx", "path": "src/a.txt"}); !strings.HasPrefix(res, "src/a.txt:7: ") {
		t.Errorf("search in one file: %.80q", res)
	}
	if res, _ := tb.call(ctx, "search", map[string]any{"pattern": `needle x{6}$`, "regex": true}); strings.Count(res, "\n") < 50 {
		t.Errorf("regex search: %.80q", res)
	}
	if _, err := tb.call(ctx, "write_file", map[string]any{"path": "src/a.txt", "content": "x"}); err == nil {
		t.Error("research toolbox wrote a file")
	}
	if _, err := tb.call(ctx, "shell", nil); err != errUnknownTool {
		t.Errorf("unknown tool: %v", err)
	}
}

func TestOneSearch(t *testing.T) {
	q := question{subject: "Store", optIdent: []string{"memStore", "fileCache", "diskLog"}, answer: 0}
	lines := []string{"var _ Store = (*memStore)(nil)", "type memStore struct{}", "func (f *fileCache) Get() {}"}
	if !oneSearch(q, lines) {
		t.Error("an assertion naming the interface and the answer is one search")
	}
	if oneSearch(q, append(lines, "// Store is like diskLog")) {
		t.Error("a line naming a wrong option too makes it ambiguous")
	}
	if oneSearch(q, []string{"x := Store(memStoreX)"}) {
		t.Error("identifiers must match as whole words")
	}
	if oneSearch(question{subject: "sum", optIdent: []string{"mean", "clamp"}, answer: 0},
		[]string{"export function mean(xs) {", "  return sum(xs) / xs.length;"}) {
		t.Error("a call on its own line does not name the caller")
	}
}

func TestFileGives(t *testing.T) {
	q := question{subjectFile: "a.go", optFile: []string{"b.go", "a.go", "c.go"}, answer: 1}
	if !q.fileGives() {
		t.Error("the only option in the subject's file is the answer")
	}
	q.optFile[0] = "a.go"
	if q.fileGives() {
		t.Error("two options in the subject's file do not give it away")
	}
}
