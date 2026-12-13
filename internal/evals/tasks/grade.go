package tasks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/flightway01/songbird/internal/evals/lang"
	"github.com/flightway01/songbird/internal/evals/model"
	"github.com/flightway01/songbird/internal/evals/sandbox"
)

// Engine runs a repo's tests in throwaway sandboxed copies.
type Engine struct {
	Layout      Layout
	Runner      sandbox.Runner
	Adapter     lang.Adapter
	Repo        string
	Tree        string
	TestTimeout time.Duration
	OutputCap   int
}

// TestRun is the outcome of one test run.
type TestRun struct {
	Passed     bool
	LoadFailed bool // the code did not compile or load
	TimedOut   bool
	Output     string
	Duration   time.Duration
	Err        error // could not run at all
	Slept      int   // runs thrown away because the machine slept
}

// RunTests runs u's tests on a fresh copy of the snapshot with file (a
// repo-relative path) replaced by content, when file is not empty.
func (e *Engine) RunTests(ctx context.Context, u lang.Unit, file string, content []byte) TestRun {
	return e.runTests(ctx, u, file, content, false)
}

// runTests runs the tests again when the machine slept during a run: the
// result of such a run (a timeout, most likely) says nothing about the code.
// With warm set the build cache is written back as the warm cache; only
// runs of the repository's own, unmodified code may do that.
func (e *Engine) runTests(ctx context.Context, u lang.Unit, file string, content []byte, warm bool) TestRun {
	slept := 0
	for {
		sp := startSpan()
		tr := e.runTestsOnce(ctx, u, file, content, warm)
		if sp.slept() == 0 || slept == maxSleepRetries || ctx.Err() != nil {
			tr.Slept = slept
			return tr
		}
		slept++
	}
}

func (e *Engine) runTestsOnce(ctx context.Context, u lang.Unit, file string, content []byte, warm bool) TestRun {
	warmDir := e.Layout.WarmCache(e.Repo, e.Tree)
	ws, cleanup, err := e.Layout.workspace(e.Layout.Snapshot(e.Repo, e.Tree), warmDir, e.Adapter.UsesCache())
	if err != nil {
		return TestRun{Err: err}
	}
	defer cleanup()
	if file != "" {
		p := filepath.Join(ws.Repo, filepath.FromSlash(file))
		if err := os.WriteFile(p, content, 0o600); err != nil {
			return TestRun{Err: err}
		}
	}
	tc, err := e.Adapter.Test(u, ws)
	if err != nil {
		return TestRun{Err: err}
	}
	timeout := e.TestTimeout
	if u.TimeoutMs > 0 {
		if d := time.Duration(u.TimeoutMs) * time.Millisecond; timeout <= 0 || d < timeout {
			timeout = d
		}
	}
	res := e.Runner.Run(ctx, sandbox.Spec{
		Root: ws.Root, Dir: ws.Repo, Args: tc.Args, Env: tc.Env, Path: tc.Path, ReadPaths: tc.ReadPaths,
		Timeout: timeout, OutputCap: e.OutputCap,
	})
	tr := TestRun{Passed: res.OK(), TimedOut: res.TimedOut, Output: string(res.Output), Duration: res.Duration, Err: res.Err}
	if !tr.Passed && !tr.TimedOut {
		tr.LoadFailed = e.Adapter.LoadFailed(res.Output)
	}
	if warm && tr.Passed && ws.Cache != "" {
		tmp := warmDir + ".new"
		_ = os.RemoveAll(tmp)
		if os.Rename(ws.Cache, tmp) == nil {
			_ = os.RemoveAll(warmDir)
			_ = os.Rename(tmp, warmDir)
		}
	}
	return tr
}

// Grade is the outcome of grading one answer.
type Grade struct {
	Passed bool
	// Reason is a short class: passed, no-code, does-not-fit, does-not-compile,
	// tests-failed, tests-timed-out, wrong-answer, no-answer, error.
	Reason string
	// Detail explains the reason in a few words; it never holds code.
	Detail   string
	Output   string // test output, kept in the data directory only
	Duration time.Duration
	// Slept counts test runs thrown away because the machine slept.
	Slept int
	// Err is set when the engine itself failed (sandbox, copy, toolchain):
	// the answer was not graded at all.
	Err error
}

// GradeReply pulls the answer out of a model's raw reply and grades it.
func (e *Engine) GradeReply(ctx context.Context, t Task, reply string) Grade {
	if t.Kind == "research" {
		letter := model.ExtractChoice(reply, len(t.Choices))
		switch {
		case letter == "":
			return Grade{Reason: "no-answer", Detail: "no choice letter found in the reply"}
		case letter == t.Answer:
			return Grade{Passed: true, Reason: "passed"}
		default:
			return Grade{Reason: "wrong-answer", Detail: "chose " + letter}
		}
	}
	code, ok := model.ExtractCode(reply, t.Unit.Ident)
	if !ok {
		return Grade{Reason: "no-code", Detail: "no code found in the reply"}
	}
	return e.GradeCode(ctx, t, code)
}

// GradeCode splices code into the task's base file and runs the tests.
func (e *Engine) GradeCode(ctx context.Context, t Task, code string) Grade {
	file, err := e.Adapter.Splice([]byte(t.Base), t.Unit, code)
	if err != nil {
		return Grade{Reason: "does-not-fit", Detail: oneLine(err.Error())}
	}
	return e.gradeFile(ctx, t, file)
}

// gradeFile runs the task's tests with the unit's file replaced by file.
func (e *Engine) gradeFile(ctx context.Context, t Task, file []byte) Grade {
	tr := e.RunTests(ctx, t.Unit, t.Unit.File, file)
	g := Grade{Output: tr.Output, Duration: tr.Duration, Slept: tr.Slept}
	switch {
	case tr.Err != nil:
		g.Reason, g.Detail, g.Err = "error", oneLine(tr.Err.Error()), tr.Err
	case tr.Passed:
		g.Passed, g.Reason = true, "passed"
	case tr.TimedOut:
		g.Reason = "tests-timed-out"
	case tr.LoadFailed:
		g.Reason = "does-not-compile"
	default:
		g.Reason = "tests-failed"
	}
	return g
}

func oneLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

// String formats a grade for a log line: no code, no output.
func (g Grade) String() string {
	if g.Detail == "" {
		return g.Reason
	}
	return fmt.Sprintf("%s (%s)", g.Reason, g.Detail)
}
