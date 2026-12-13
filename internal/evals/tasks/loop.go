package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/flightway01/songbird/internal/evals/config"
	"github.com/flightway01/songbird/internal/evals/model"
)

// Loop mode: the model is not shown the code. It gets tools over the task's
// tree and works in steps, as a coding tool does. The engine drives the
// loop itself, speaking OpenAI-style tool calls.
//
// File tools are carried out by the engine in Go, never by a shell: paths
// are confined to the task's snapshot by os.Root (absolute paths, ".." and
// symlinks out are refused), and writes go to an in-memory copy of the one
// file the task is about. run_tests is the only tool that executes code,
// and it runs through the sandbox runner in a throwaway copy, as grading
// does. The grade is the repository's tests on the final file, never what
// the model says.

// Loop failure reasons, beside the one-shot ones.
const (
	ReasonOutOfSteps  = "out-of-steps"
	ReasonOutOfTokens = "out-of-tokens"
	ReasonLoopTimeout = "loop-timed-out"
	ReasonBadToolCall = "bad-tool-call"
	ReasonNoEdit      = "no-edit"
)

// LoopSystem is the system prompt in loop mode.
const LoopSystem = "You are a careful software engineer working in a real repository through the tools provided. " +
	"Paths are relative to the repository root. Use the tools to look at the code before you answer; " +
	"call tools by the tool-calling interface, not by writing JSON in your reply."

// Tool output caps, so one call cannot flood the conversation.
const (
	maxReadLines   = 400
	maxToolBytes   = 24 << 10
	maxListEntries = 300
	maxSearchHits  = 80
	maxHitLine     = 200
	maxTestTail    = 4 << 10
	maxFileBytes   = 1 << 20
)

// LoopPrompt is the user message for a task in loop mode, or "" when the
// task has no loop form (a research task built before loop mode existed,
// or one dropped as answerable by a single search).
func LoopPrompt(t Task) string {
	switch t.Kind {
	case "build":
		return fmt.Sprintf("In `%s`, the body of the function `%s` has been removed (it is marked with a TODO comment). "+
			"Write the body so that the repository's tests pass. You may change only `%s`; use read_file to see it, "+
			"write_file or replace_in_file to change it, and run_tests to check. When you are done, reply with a short "+
			"message saying so, without calling a tool.", t.Unit.File, t.Unit.Name, t.Unit.File)
	case "verify":
		return fmt.Sprintf("Exactly one small defect has been introduced into the function `%s` in `%s`; the repository's "+
			"tests now fail because of it. Find it and fix it, changing nothing else. You may change only `%s`; use "+
			"read_file to see it, write_file or replace_in_file to change it, and run_tests to check. When you are done, "+
			"reply with a short message saying so, without calling a tool.", t.Unit.Name, t.Unit.File, t.Unit.File)
	}
	return t.LoopPrompt
}

func loopResearchPrompt(question string, choices []string) string {
	var b strings.Builder
	b.WriteString(question)
	b.WriteString(" The code is not in this message: use the tools to find and read it.\n\nOptions:\n")
	for i, c := range choices {
		fmt.Fprintf(&b, "%c) %s\n", 'A'+i, c)
	}
	b.WriteString("\nWhen you know, reply with one line of the form `ANSWER: X`, where X is the letter of the single correct option.\n")
	return b.String()
}

func obj(props map[string]any, required ...string) map[string]any {
	o := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		o["required"] = required
	}
	return o
}

var (
	strProp = func(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
	intProp = func(d string) map[string]any { return map[string]any{"type": "integer", "description": d} }
)

// readTools are offered for every kind; editTools also for build and verify.
var readTools = []model.Tool{
	{Name: "list_files", Description: "List files under a directory of the repository (recursively).",
		Parameters: obj(map[string]any{"path": strProp("directory, relative to the repository root; default the root")})},
	{Name: "read_file", Description: "Read a file, with line numbers. Give a line range for long files.",
		Parameters: obj(map[string]any{"path": strProp("file path, relative to the repository root"),
			"start_line": intProp("first line, from 1"), "end_line": intProp("last line")}, "path")},
	{Name: "search", Description: "Search the repository's files for a fixed string (or, with regex true, a regular expression). Returns file:line: text.",
		Parameters: obj(map[string]any{"pattern": strProp("text to find"), "regex": map[string]any{"type": "boolean"},
			"path": strProp("directory to search in; default the root")}, "pattern")},
}

var editTools = []model.Tool{
	{Name: "write_file", Description: "Replace the whole content of the file the task is about.",
		Parameters: obj(map[string]any{"path": strProp("file path"), "content": strProp("the new content")}, "path", "content")},
	{Name: "replace_in_file", Description: "Replace one exact occurrence of old with new in the file the task is about.",
		Parameters: obj(map[string]any{"path": strProp("file path"), "old": strProp("exact text to replace; must occur once"),
			"new": strProp("replacement")}, "path", "old", "new")},
	{Name: "run_tests", Description: "Run the repository's tests for this task on the current files. Returns PASS or FAIL and the end of the output.",
		Parameters: obj(map[string]any{})},
}

// toolbox carries out tool calls for one attempt.
type toolbox struct {
	root     *os.Root
	writable string // the one file that may be changed; "" for research
	content  []byte // its current content
	tests    func(ctx context.Context, content []byte) TestRun
}

func (tb *toolbox) tools() []model.Tool {
	if tb.writable == "" {
		return readTools
	}
	return append(append([]model.Tool{}, readTools...), editTools...)
}

// errTool is a tool failure the model is told about; it does not end the loop.
type errTool struct{ msg string }

func (e errTool) Error() string { return e.msg }

func toolErr(format string, a ...any) error { return errTool{fmt.Sprintf(format, a...)} }

// clean turns a model-given path into a clean relative one, or refuses it.
func clean(p string, dirOK bool) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" || p == "." || p == "./" {
		if dirOK {
			return ".", nil
		}
		return "", toolErr("a path is required")
	}
	if strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.ContainsRune(p, 0) || (len(p) > 1 && p[1] == ':') {
		return "", toolErr("path %q refused: give a path relative to the repository root", p)
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return "", toolErr("path %q refused: it leaves the repository", p)
		}
	}
	return path.Clean(p), nil
}

func (tb *toolbox) readFile(p string) ([]byte, error) {
	if p == tb.writable {
		return tb.content, nil
	}
	fi, err := tb.root.Stat(p)
	if err != nil {
		return nil, toolErr("no such file: %s", p)
	}
	if fi.IsDir() {
		return nil, toolErr("%s is a directory; use list_files", p)
	}
	if fi.Size() > maxFileBytes {
		return nil, toolErr("%s is too large to read", p)
	}
	b, err := tb.root.ReadFile(p)
	if err != nil {
		return nil, toolErr("cannot read %s", p)
	}
	return b, nil
}

func skipDir(name string) bool {
	return name == ".git" || name == "node_modules" || name == "vendor"
}

// walk visits the regular files under dir, sorted, as repo-relative paths.
// A file path visits just that file, as grep would.
func (tb *toolbox) walk(dir string, visit func(p string) bool) error {
	fsys := tb.root.FS()
	fi, err := fs.Stat(fsys, dir)
	switch {
	case err != nil:
		return toolErr("no such file or directory: %s", dir)
	case fi.Mode().IsRegular():
		visit(dir)
		return nil
	case !fi.IsDir():
		return toolErr("no such file or directory: %s", dir)
	}
	return fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != dir && skipDir(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if !visit(p) {
			return fs.SkipAll
		}
		return nil
	})
}

func (tb *toolbox) call(ctx context.Context, name string, args map[string]any) (string, error) {
	str := func(k string) string { s, _ := args[k].(string); return s }
	num := func(k string) int {
		switch v := args[k].(type) {
		case float64:
			return int(v)
		case int:
			return v
		case string:
			var n int
			fmt.Sscan(v, &n)
			return n
		}
		return 0
	}
	switch name {
	case "list_files":
		dir, err := clean(str("path"), true)
		if err != nil {
			return "", err
		}
		var out []string
		more := 0
		err = tb.walk(dir, func(p string) bool {
			if len(out) < maxListEntries {
				out = append(out, p)
			} else {
				more++
			}
			return true
		})
		if err != nil {
			return "", err
		}
		if len(out) == 0 {
			return "(no files)", nil
		}
		s := strings.Join(out, "\n")
		if more > 0 {
			s += fmt.Sprintf("\n(%d more not shown; list a subdirectory)", more)
		}
		return s, nil
	case "read_file":
		p, err := clean(str("path"), false)
		if err != nil {
			return "", err
		}
		b, err := tb.readFile(p)
		if err != nil {
			return "", err
		}
		lines := strings.Split(string(b), "\n")
		from, to := max(num("start_line"), 1), num("end_line")
		if to <= 0 || to > len(lines) {
			to = len(lines)
		}
		if from > len(lines) {
			return "", toolErr("%s has %d lines", p, len(lines))
		}
		var sb strings.Builder
		shown := 0
		for i := from; i <= to; i++ {
			if shown == maxReadLines || sb.Len() > maxToolBytes {
				fmt.Fprintf(&sb, "(stopped at line %d of %d; ask for a range from line %d)\n", i-1, len(lines), i)
				break
			}
			fmt.Fprintf(&sb, "%5d  %s\n", i, lines[i-1])
			shown++
		}
		return sb.String(), nil
	case "search":
		pat := str("pattern")
		if pat == "" {
			return "", toolErr("pattern is required")
		}
		match := func(s string) bool { return strings.Contains(s, pat) }
		if re, _ := args["regex"].(bool); re {
			rx, err := regexp.Compile(pat)
			if err != nil {
				return "", toolErr("bad regular expression: %v", err)
			}
			match = rx.MatchString
		}
		dir, err := clean(str("path"), true)
		if err != nil {
			return "", err
		}
		var hits []string
		more := 0
		err = tb.walk(dir, func(p string) bool {
			b, err := tb.readFile(p)
			if err != nil || bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0 {
				return true
			}
			for i, line := range strings.Split(string(b), "\n") {
				if match(line) {
					if len(hits) < maxSearchHits {
						if len(line) > maxHitLine {
							line = line[:maxHitLine] + "..."
						}
						hits = append(hits, fmt.Sprintf("%s:%d: %s", p, i+1, strings.TrimSpace(line)))
					} else {
						more++
					}
				}
			}
			return true
		})
		if err != nil {
			return "", err
		}
		if len(hits) == 0 {
			return "no matches", nil
		}
		s := strings.Join(hits, "\n")
		if more > 0 {
			s += fmt.Sprintf("\n(%d more matches not shown; narrow the pattern or the path)", more)
		}
		return s, nil
	case "write_file", "replace_in_file":
		if tb.writable == "" {
			return "", toolErr("this task does not change files")
		}
		p, err := clean(str("path"), false)
		if err != nil {
			return "", err
		}
		if p != tb.writable {
			return "", toolErr("only %s may be changed in this task", tb.writable)
		}
		if name == "write_file" {
			c, ok := args["content"].(string)
			if !ok {
				return "", toolErr("content is required")
			}
			if len(c) > maxFileBytes {
				return "", toolErr("content too large")
			}
			tb.content = []byte(c)
			return fmt.Sprintf("wrote %s (%d lines)", p, strings.Count(c, "\n")+1), nil
		}
		old, nw := str("old"), str("new")
		if old == "" {
			return "", toolErr("old is required")
		}
		switch n := strings.Count(string(tb.content), old); n {
		case 0:
			return "", toolErr("old text not found in %s", p)
		case 1:
			tb.content = []byte(strings.Replace(string(tb.content), old, nw, 1))
			return "replaced 1 occurrence in " + p, nil
		default:
			return "", toolErr("old text occurs %d times in %s; include more context so it occurs once", n, p)
		}
	case "run_tests":
		if tb.tests == nil {
			return "", toolErr("this task has no tests to run")
		}
		tr := tb.tests(ctx, tb.content)
		if tr.Err != nil {
			return "", tr.Err // an engine fault, not the model's
		}
		verdict := "FAIL"
		switch {
		case tr.Passed:
			verdict = "PASS"
		case tr.TimedOut:
			verdict = "FAIL (timed out)"
		}
		out := tr.Output
		if len(out) > maxTestTail {
			out = "..." + out[len(out)-maxTestTail:]
		}
		return verdict + "\n" + out, nil
	}
	return "", errUnknownTool
}

var errUnknownTool = errors.New("unknown tool")

// LoopLimits bound one attempt.
type LoopLimits struct {
	config.Loop
	MaxReply int           // max_tokens per reply
	Call     time.Duration // timeout per model call
}

// LoopOutcome is what one loop attempt did.
type LoopOutcome struct {
	Grade
	Steps            int
	Tools            map[string]int
	PromptTokens     int
	CompletionTokens int
	ModelTime        time.Duration
	Finish           string
	Backend, Model   string
	ModelErr         error // the endpoint failed or timed out
	Final            string
	// Transcript is the whole conversation, kept in the data directory
	// with the result (it holds the company's code) for reading failures.
	Transcript []model.Message
}

// ToolCaller is a model client that can offer tools.
type ToolCaller interface {
	ChatTools(ctx context.Context, r model.ToolRequest) (model.ToolReply, error)
}

// looksLikeToolJSON spots a tool call written as text instead of through
// the interface: a JSON object with a "name" field, perhaps fenced.
var toolJSON = regexp.MustCompile(`(?s)^\s*(?:` + "```" + `(?:json)?\s*)?\{\s*"(?:name|function|tool)"\s*:`)

// RunLoop runs one task in loop mode and grades it.
func (e *Engine) RunLoop(ctx context.Context, t Task, c ToolCaller, call string, lim LoopLimits, temp float64,
	extra map[string]any, headers map[string]string) (out LoopOutcome) {
	out = LoopOutcome{Tools: map[string]int{}}
	root, err := os.OpenRoot(e.Layout.Snapshot(e.Repo, e.Tree))
	if err != nil {
		out.Reason, out.Err = "error", err
		return out
	}
	defer root.Close()
	tb := &toolbox{root: root}
	start := []byte(t.Base)
	if t.Kind == "build" {
		// The model starts from the file with the body removed, never from
		// the grader's stub (a Go stub keeps the original body after an
		// early return, so it compiles).
		if start, err = e.Adapter.Blank([]byte(t.Base), t.Unit); err != nil {
			out.Reason, out.Err = "error", err
			return out
		}
	}
	if t.Kind != "research" {
		tb.writable, tb.content = t.Unit.File, start
		tb.tests = func(ctx context.Context, content []byte) TestRun {
			return e.RunTests(ctx, t.Unit, t.Unit.File, content)
		}
	}
	msgs := []model.Message{{Role: "system", Content: LoopSystem}, {Role: "user", Content: LoopPrompt(t)}}
	defer func() { out.Transcript = msgs }()
	loopCtx := ctx
	if lim.MaxTime > 0 {
		var cancel context.CancelFunc
		loopCtx, cancel = context.WithTimeout(ctx, lim.MaxTime.D())
		defer cancel()
	}
	toolNames := map[string]bool{}
	var names []string
	for _, tl := range tb.tools() {
		toolNames[tl.Name] = true
		names = append(names, tl.Name)
	}
	sort.Strings(names)
	warned := false
	stop := "" // why the loop ended early
	final := false
	for out.Steps < lim.MaxSteps {
		if loopCtx.Err() != nil {
			stop = ReasonLoopTimeout
			break
		}
		out.Steps++
		rep, err := c.ChatTools(loopCtx, model.ToolRequest{Model: call, Messages: msgs, Tools: tb.tools(),
			MaxTokens: lim.MaxReply, Temperature: temp, Seed: t.Seed, Extra: extra, Timeout: lim.Call, Headers: headers})
		out.ModelTime += rep.Total
		out.PromptTokens += rep.PromptTokens
		out.CompletionTokens += rep.CompletionTokens
		out.Finish = rep.FinishReason
		if rep.Backend != "" {
			out.Backend, out.Model = rep.Backend, rep.Model
		}
		if err != nil {
			if loopCtx.Err() != nil && ctx.Err() == nil {
				stop = ReasonLoopTimeout
				break
			}
			out.ModelErr = err
			return out
		}
		msgs = append(msgs, rep.Message)
		if lim.MaxTokens > 0 && out.PromptTokens+out.CompletionTokens > lim.MaxTokens {
			stop = ReasonOutOfTokens
			break
		}
		calls := rep.Message.ToolCalls
		if len(calls) == 0 {
			text := rep.Message.Content
			answered := t.Kind == "research" && model.ExtractChoice(text, len(t.Choices)) != ""
			if !answered && toolJSON.MatchString(model.StripThink(text)) {
				if warned {
					out.Reason, out.Detail = ReasonBadToolCall, "wrote a tool call as text again after being told how to call tools"
					return out
				}
				warned = true
				msgs = append(msgs, model.Message{Role: "user", Content: "That looks like a tool call written as text, which is not run. " +
					"Call tools through the tool-calling interface. The tools are: " + strings.Join(names, ", ") + ". Or give your final answer."})
				continue
			}
			out.Final = text
			final = true
			break
		}
		for _, tc := range calls {
			name := tc.Function.Name
			var args map[string]any
			argErr := json.Unmarshal([]byte(orEmptyObject(tc.Function.Arguments)), &args)
			var result string
			switch {
			case !toolNames[name] || argErr != nil:
				why := fmt.Sprintf("there is no tool named %q", name)
				if toolNames[name] {
					why = "its arguments are not a JSON object"
				}
				if warned {
					out.Reason, out.Detail = ReasonBadToolCall, "a second tool call that could not be used: "+why
					return out
				}
				warned = true
				out.Tools["(bad)"]++
				result = "Error: that tool call could not be used: " + why + ". The tools are: " + strings.Join(names, ", ") + "."
			default:
				out.Tools[name]++
				res, err := tb.call(loopCtx, name, args)
				var te errTool
				switch {
				case err == nil:
					result = res
				case errors.As(err, &te):
					result = "Error: " + te.msg
				default:
					if loopCtx.Err() != nil && ctx.Err() == nil {
						result = "Error: out of time"
						break
					}
					out.Reason, out.Detail, out.Err = "error", oneLine(err.Error()), err
					return out
				}
			}
			msgs = append(msgs, model.Message{Role: "tool", ToolCallID: tc.ID, Content: result})
		}
	}
	if !final && stop == "" {
		stop = ReasonOutOfSteps
	}
	if t.Kind == "research" {
		if !final {
			out.Reason, out.Detail = stop, fmt.Sprintf("no answer after %d steps", out.Steps)
			return out
		}
		g := e.GradeReply(ctx, t, out.Final)
		out.Grade = g
		return out
	}
	// Build and verify: the tests on the final file are the grade, whatever
	// the model said and however the loop ended.
	if bytes.Equal(tb.content, start) {
		out.Reason, out.Detail = ReasonNoEdit, "the file was not changed"
		if stop != "" {
			out.Reason, out.Detail = stop, "the file was not changed"
		}
		return out
	}
	out.Grade = e.gradeFile(ctx, t, tb.content)
	if !out.Passed && stop != "" {
		out.Detail = out.Reason
		out.Reason = stop
	}
	return out
}

func orEmptyObject(s string) string {
	if strings.TrimSpace(s) == "" {
		return "{}"
	}
	return s
}
