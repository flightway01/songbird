package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/flightway01/songbird/internal/evals/config"
	"github.com/flightway01/songbird/internal/evals/model"
)

// Result is one graded attempt. Reply and Output stay in the data
// directory; nothing prints them.
type Result struct {
	TaskID   string    `json:"task"`
	Repo     string    `json:"repo"`
	Commit   string    `json:"commit"`
	Kind     string    `json:"kind"`
	Set      string    `json:"set"`
	Model    string    `json:"model"`
	Call     string    `json:"call"`
	Endpoint string    `json:"endpoint"`
	Sandbox  string    `json:"sandbox"`
	Time     time.Time `json:"time"`

	Passed bool   `json:"passed"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`

	TTFBms           int64  `json:"ttfb_ms"`
	ModelMs          int64  `json:"model_ms"`
	GradeMs          int64  `json:"grade_ms"`
	PromptTokens     int    `json:"prompt_tokens,omitempty"`
	CompletionTokens int    `json:"completion_tokens,omitempty"`
	Finish           string `json:"finish,omitempty"`
	// RoutedTo is "<backend>/<model>" when the endpoint was the Songbird
	// gateway and said where it sent the request.
	RoutedTo string `json:"routed_to,omitempty"`

	// Mode is oneshot or loop; results recorded before loop mode existed
	// have none and are one-shot (see ModeOf).
	Mode string `json:"mode,omitempty"`
	// Loop mode: replies the model gave, tool calls by name ("(bad)" for
	// one that could not be used), and wall time of the whole loop.
	Steps  int            `json:"steps,omitempty"`
	Tools  map[string]int `json:"tools,omitempty"`
	LoopMs int64          `json:"loop_ms,omitempty"`
	// Transcript is the loop's conversation; data directory only.
	Transcript []model.Message `json:"transcript,omitempty"`

	// Slept counts attempts (model calls or test runs) thrown away and run
	// again because the machine slept during them.
	Slept int `json:"slept,omitempty"`

	Reply  string `json:"reply,omitempty"`
	Output string `json:"output,omitempty"`
}

// Caller is what RunModel needs from a model client.
type Caller interface {
	Chat(ctx context.Context, r model.Request) (model.Reply, error)
}

// RunOptions configure RunModel.
type RunOptions struct {
	Model, Call, Endpoint string
	Client                Caller
	Extra                 map[string]any
	Timeout               time.Duration
	MaxTokens             int
	Temperature           float64
	// Headers, when set, gives the request headers for a task (the
	// gateway's repo and task hints).
	Headers func(Task) map[string]string
	// Mode is oneshot (default) or loop; Loop bounds each loop attempt.
	Mode string
	Loop config.Loop
	// CallConcurrency bounds model calls; GradeConcurrency bounds test runs.
	CallConcurrency, GradeConcurrency int
	// Engines grade tasks, one per repo.
	Engines map[string]*Engine
	// Out, when set, gets each result appended as a JSON line.
	Out string
	// Log gets one line per task. It never holds code or replies.
	Log func(format string, args ...any)
}

// RunModel asks the model every task, grades each reply, and returns the
// results in task order.
func RunModel(ctx context.Context, ts []Task, o RunOptions) ([]Result, error) {
	logf := o.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}
	var out *os.File
	if o.Out != "" {
		if err := os.MkdirAll(filepath.Dir(o.Out), 0o700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(o.Out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		out = f
	}
	type answered struct {
		i     int
		reply model.Reply
		err   error
		slept int
	}
	results := make([]Result, len(ts))
	calls := make(chan int)
	graded := make(chan answered)
	var mu sync.Mutex
	done := 0
	// An engine fault (sandbox, copy, toolchain) stops the run: it is not
	// the model's failure and must not be scored as one.
	var engineErr error
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	record := func(i int, r Result) {
		mu.Lock()
		defer mu.Unlock()
		results[i] = r
		done++
		if out != nil {
			b, _ := json.Marshal(r)
			_, _ = out.Write(append(b, '\n'))
		}
		logf("%d/%d %s %s %s: %s (model %.1fs, grade %.1fs)", done, len(ts), r.Model, r.TaskID, r.Kind,
			map[bool]string{true: "PASS", false: "fail"}[r.Passed]+" "+r.Reason, float64(r.ModelMs)/1000, float64(r.GradeMs)/1000)
	}

	var callers sync.WaitGroup
	for range max(1, o.CallConcurrency) {
		callers.Add(1)
		go func() {
			defer callers.Done()
			for i := range calls {
				t := ts[i]
				if o.Mode == config.ModeLoop {
					runLoopTask(ctx, i, t, o, logf, func(r Result, err error) {
						if err != nil {
							mu.Lock()
							if engineErr == nil {
								engineErr = fmt.Errorf("task %s: %w", t.ID, err)
							}
							mu.Unlock()
							stop()
							return
						}
						if ctx.Err() == nil {
							record(i, r)
						}
					})
					continue
				}
				var rep model.Reply
				var err error
				slept := 0
				var hdr map[string]string
				if o.Headers != nil {
					hdr = o.Headers(t)
				}
				for {
					sp := startSpan()
					rep, err = o.Client.Chat(ctx, model.Request{
						Model: o.Call, System: System, User: t.Prompt, MaxTokens: o.MaxTokens,
						Temperature: o.Temperature, Seed: t.Seed, Extra: o.Extra, Timeout: o.Timeout, Headers: hdr,
					})
					gap := sp.slept()
					if gap == 0 || slept == maxSleepRetries || ctx.Err() != nil {
						break
					}
					slept++
					logf("%s %s: the machine slept for %s during the model call; asking again", o.Model, t.ID, gap.Round(time.Second))
				}
				graded <- answered{i, rep, err, slept}
			}
		}()
	}
	var graders sync.WaitGroup
	for range max(1, o.GradeConcurrency) {
		graders.Add(1)
		go func() {
			defer graders.Done()
			for a := range graded {
				t := ts[a.i]
				r := Result{TaskID: t.ID, Repo: t.Repo, Commit: t.Commit, Kind: t.Kind, Set: t.Set, Model: o.Model,
					Call: o.Call, Endpoint: o.Endpoint, Time: time.Now().UTC(),
					TTFBms: a.reply.TTFB.Milliseconds(), ModelMs: a.reply.Total.Milliseconds(),
					PromptTokens: a.reply.PromptTokens, CompletionTokens: a.reply.CompletionTokens,
					Finish: a.reply.FinishReason, Reply: a.reply.Text, Slept: a.slept, Mode: config.ModeOneshot}
				if a.reply.Backend != "" {
					r.RoutedTo = a.reply.Backend + "/" + a.reply.Model
				}
				eng := o.Engines[t.Repo]
				if eng != nil {
					r.Sandbox = eng.Runner.Name()
				}
				switch {
				case errors.Is(a.err, model.ErrTimeout):
					r.Reason, r.Detail = "model-timed-out", "no complete reply within "+o.Timeout.String()
				case a.err != nil:
					r.Reason, r.Detail = "model-error", oneLine(a.err.Error())
				case eng == nil:
					r.Reason, r.Detail = "error", "no grader for repo "+t.Repo
				default:
					start := time.Now()
					g := eng.GradeReply(ctx, t, a.reply.Text)
					r.GradeMs = time.Since(start).Milliseconds()
					r.Passed, r.Reason, r.Detail, r.Output = g.Passed, g.Reason, g.Detail, g.Output
					r.Slept += g.Slept
					if CutOff(a.reply.FinishReason, r.Reason) {
						r.Reason, r.Detail = "cut-off", "the reply ended on the output or context limit ("+r.Reason+")"
					}
					if g.Err != nil {
						mu.Lock()
						if engineErr == nil {
							engineErr = fmt.Errorf("task %s: %w", t.ID, g.Err)
						}
						mu.Unlock()
						stop()
						continue
					}
				}
				if ctx.Err() != nil {
					continue
				}
				record(a.i, r)
			}
		}()
	}
	go func() {
		defer close(calls)
		for i := range ts {
			select {
			case calls <- i:
			case <-ctx.Done():
				return
			}
		}
	}()
	callers.Wait()
	close(graded)
	graders.Wait()
	if engineErr != nil {
		return results[:0], engineErr
	}
	if err := ctx.Err(); err != nil {
		return results[:0], err
	}
	return results, nil
}

// ModeOf is a result's mode; results from before loop mode are one-shot.
func ModeOf(r Result) string {
	if r.Mode == "" {
		return config.ModeOneshot
	}
	return r.Mode
}

// runLoopTask runs one task in loop mode, retrying when the machine slept,
// and hands the result (or an engine fault) to done.
func runLoopTask(ctx context.Context, i int, t Task, o RunOptions, logf func(string, ...any), done func(Result, error)) {
	r := Result{TaskID: t.ID, Repo: t.Repo, Commit: t.Commit, Kind: t.Kind, Set: t.Set, Model: o.Model,
		Call: o.Call, Endpoint: o.Endpoint, Mode: config.ModeLoop}
	eng := o.Engines[t.Repo]
	tc, ok := o.Client.(ToolCaller)
	switch {
	case eng == nil:
		r.Time, r.Reason, r.Detail = time.Now().UTC(), "error", "no grader for repo "+t.Repo
		done(r, nil)
		return
	case !ok:
		done(r, fmt.Errorf("the model client cannot offer tools"))
		return
	}
	r.Sandbox = eng.Runner.Name()
	var hdr map[string]string
	if o.Headers != nil {
		hdr = o.Headers(t)
	}
	lim := LoopLimits{Loop: o.Loop, MaxReply: o.MaxTokens, Call: o.Timeout}
	var lo LoopOutcome
	var took time.Duration
	slept := 0
	for {
		sp := startSpan()
		start := time.Now()
		lo = eng.RunLoop(ctx, t, tc, o.Call, lim, o.Temperature, o.Extra, hdr)
		took = time.Since(start)
		gap := sp.slept()
		if gap == 0 || slept == maxSleepRetries || ctx.Err() != nil {
			break
		}
		slept++
		logf("%s %s: the machine slept for %s during the loop; running it again", o.Model, t.ID, gap.Round(time.Second))
	}
	if lo.Err != nil {
		done(r, lo.Err)
		return
	}
	r.Time = time.Now().UTC()
	r.Passed, r.Reason, r.Detail, r.Output = lo.Passed, lo.Reason, lo.Detail, lo.Output
	r.Steps, r.Tools, r.Finish = lo.Steps, lo.Tools, lo.Finish
	r.PromptTokens, r.CompletionTokens = lo.PromptTokens, lo.CompletionTokens
	r.ModelMs, r.LoopMs, r.GradeMs = lo.ModelTime.Milliseconds(), took.Milliseconds(), lo.Duration.Milliseconds()
	r.Reply, r.Slept, r.Transcript = lo.Final, slept+lo.Slept, lo.Transcript
	if lo.Backend != "" {
		r.RoutedTo = lo.Backend + "/" + lo.Model
	}
	switch {
	case errors.Is(lo.ModelErr, model.ErrTimeout):
		r.Reason, r.Detail = "model-timed-out", "no complete reply within "+o.Timeout.String()
	case lo.ModelErr != nil:
		r.Reason, r.Detail = "model-error", oneLine(lo.ModelErr.Error())
	case !r.Passed && CutOff(lo.Finish, r.Reason):
		r.Reason, r.Detail = "cut-off", "the last reply ended on the output or context limit ("+r.Reason+")"
	}
	done(r, nil)
}

// CutOff reports whether a failed answer is one the output or context
// limit cut short: the reply ended on the limit and nothing gradable came
// of it. Scores count it apart, since it measures the limit, not the model.
func CutOff(finish, reason string) bool {
	if finish != "length" {
		return false
	}
	switch reason {
	case "no-code", "no-answer", "does-not-fit", "does-not-compile":
		return true
	}
	return false
}

// LoadResults reads every result recorded for a model.
func (l Layout) LoadResults(modelName string) ([]Result, error) {
	rs, err := readJSONL[Result](l.Results(modelName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return rs, err
}
