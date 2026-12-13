package tasks

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/evals/lang"
	"github.com/flightway01/songbird/internal/evals/model"
	"github.com/flightway01/songbird/internal/evals/sandbox"
)

// fakeSleep makes the wall clock jump 75 minutes, as when a laptop sleeps,
// while the monotonic clock does not move.
func fakeSleep(t *testing.T) func() {
	t.Helper()
	var offset time.Duration
	clockMu.Lock()
	orig := wallNow
	wallNow = func() time.Time { return time.Now().Round(0).Add(offset) }
	clockMu.Unlock()
	t.Cleanup(func() {
		clockMu.Lock()
		wallNow = orig
		clockMu.Unlock()
	})
	return func() {
		clockMu.Lock()
		offset += 75 * time.Minute
		clockMu.Unlock()
	}
}

type sleepyCaller struct {
	sleep func()
	calls int
}

func (s *sleepyCaller) Chat(context.Context, model.Request) (model.Reply, error) {
	s.calls++
	if s.calls == 1 {
		s.sleep()
		return model.Reply{}, model.ErrTimeout
	}
	return model.Reply{Text: "ANSWER: B", Total: 2 * time.Second}, nil
}

func TestSleepDuringModelCallIsRetried(t *testing.T) {
	c := &sleepyCaller{sleep: fakeSleep(t)}
	task := Task{ID: "research-x", Repo: "r", Kind: "research", Choices: []string{"a", "b", "c", "d"}, Answer: "B"}
	rs, err := RunModel(context.Background(), []Task{task}, RunOptions{Model: "m", Client: c,
		Engines: map[string]*Engine{"r": {Runner: sandbox.Unsafe{}}}})
	if err != nil {
		t.Fatal(err)
	}
	if c.calls != 2 || !rs[0].Passed || rs[0].Slept != 1 || rs[0].ModelMs != 2000 {
		t.Fatalf("calls %d, result %+v", c.calls, rs[0])
	}
}

type sleepyRunner struct {
	sleep func()
	runs  int
}

func (*sleepyRunner) Name() string { return "sleepy" }
func (s *sleepyRunner) Run(context.Context, sandbox.Spec) sandbox.Result {
	s.runs++
	if s.runs == 1 {
		s.sleep()
		return sandbox.Result{TimedOut: true, ExitCode: -1}
	}
	return sandbox.Result{}
}

func TestSleepDuringTestRunIsRetried(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not found")
	}
	l := Layout{Dir: t.TempDir()}
	if err := os.MkdirAll(l.Snapshot("r", "tree"), 0o700); err != nil {
		t.Fatal(err)
	}
	run := &sleepyRunner{sleep: fakeSleep(t)}
	ad, _ := Adapter("node")
	e := &Engine{Layout: l, Runner: run, Adapter: ad, Repo: "r", Tree: "tree"}
	tr := e.RunTests(context.Background(), lang.Unit{Target: "t.test.mjs"}, "", nil)
	if run.runs != 2 || !tr.Passed || tr.TimedOut || tr.Slept != 1 {
		t.Fatalf("runs %d, %+v", run.runs, tr)
	}
}

func TestNoSleepNoRetry(t *testing.T) {
	sp := startSpan()
	if sp.slept() != 0 {
		t.Fatal("a span with no sleep reported one")
	}
}

func TestCutOffNeedsTheLimitAndNoAnswer(t *testing.T) {
	for _, c := range []struct {
		finish, reason string
		want           bool
	}{
		{"length", "no-code", true},
		{"length", "no-answer", true},
		{"length", "does-not-compile", true},
		{"length", "tests-failed", false}, // a whole answer that is wrong is the model's
		{"stop", "no-code", false},
		{"", "no-code", false},
	} {
		if got := CutOff(c.finish, c.reason); got != c.want {
			t.Errorf("CutOff(%q, %q) = %v", c.finish, c.reason, got)
		}
	}
}
