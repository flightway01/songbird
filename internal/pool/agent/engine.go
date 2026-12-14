package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/flightway01/songbird/internal/pool/wire"
)

// Process is a running engine.
type Process interface {
	// Done is closed when the process exits.
	Done() <-chan struct{}
	// Stop ends the process and waits for it.
	Stop()
}

// EngineSpec is what one engine is started with.
type EngineSpec struct {
	Model string // name requests use
	Path  string // model file
	Port  int    // loopback port
	Slots int    // requests at once
	// Context is the tokens of context each request gets; the engine's
	// total is Context x Slots.
	Context int
}

// Launcher starts an engine serving one model file on 127.0.0.1:port.
type Launcher interface {
	Launch(spec EngineSpec) (Process, error)
}

// ExecLauncher runs the engine's server program (llama.cpp's llama-server,
// or anything taking the same flags) as a child process. Its output goes
// to a size-capped log file per model, never to the coordinator.
type ExecLauncher struct {
	Path    string   // program; found on PATH when not absolute
	Args    []string // extra arguments
	LogDir  string
	LogCap  int64 // bytes per log file; default 4 MB
	Env     []string
	Timeout time.Duration
	// Guard, when set, starts a guard beside each engine that stops it if
	// the agent dies (see RunGuard).
	Guard GuardCommand

	// commandOf returns a running process's command line; nil means ask
	// ps. Tests set it, since ps is a setuid program that a sandbox refuses.
	commandOf func(pid int) (string, error)
}

func psCommand(pid int) (string, error) {
	out, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	return string(out), err
}

type execProc struct {
	cmd  *exec.Cmd
	done chan struct{}
	log  *cappedFile
}

// signal sends sig to the engine's whole process group.
func (p *execProc) signal(sig syscall.Signal) { syscall.Kill(-p.cmd.Process.Pid, sig) }

func (p *execProc) Done() <-chan struct{} { return p.done }

func (p *execProc) Stop() {
	select {
	case <-p.done:
		return
	default:
	}
	p.signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		p.signal(syscall.SIGKILL)
		<-p.done
	}
}

// Launch implements Launcher.
func (l ExecLauncher) Launch(spec EngineSpec) (Process, error) {
	model := spec.Model
	args := []string{"-m", spec.Path, "--host", "127.0.0.1", "--port", fmt.Sprint(spec.Port), "--alias", model,
		"--parallel", fmt.Sprint(spec.Slots)}
	if spec.Context > 0 {
		args = append(args, "--ctx-size", fmt.Sprint(spec.Context*spec.Slots))
	}
	args = append(args, l.Args...)
	cmd := exec.Command(l.Path, args...)
	cmd.Env = append(os.Environ(), l.Env...)
	capBytes := l.LogCap
	if capBytes <= 0 {
		capBytes = 4 << 20
	}
	lf, err := openCapped(filepath.Join(l.LogDir, "engine-"+model+".log"), capBytes)
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = lf, lf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // its own group, stopped as one
	// Once the engine itself has exited, wait this long at most for its
	// output to close. A child of the engine that outlives it would
	// otherwise hold the log open and keep the engine looking alive.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		lf.Close()
		return nil, err
	}
	p := &execProc{cmd: cmd, done: make(chan struct{}), log: lf}
	pidFile := l.pidFile(model)
	os.WriteFile(pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
	var g *guard
	if l.Guard != nil {
		var err error
		if g, err = startGuard(l.Guard, cmd.Process.Pid, filepath.Join(l.LogDir, "engine-"+model+".guard.log")); err != nil {
			p.signal(syscall.SIGKILL)
			cmd.Wait()
			os.Remove(pidFile)
			lf.Close()
			return nil, fmt.Errorf("starting the engine's guard: %w", err)
		}
	}
	go func() {
		cmd.Wait()
		if g != nil {
			g.release()
		}
		os.Remove(pidFile)
		lf.Close()
		close(p.done)
	}()
	return p, nil
}

func (l ExecLauncher) pidFile(model string) string {
	return filepath.Join(l.LogDir, "engine-"+model+".pid")
}

// Reap stops engines left running by an earlier agent that died without
// stopping them (killed outright, say). It only signals a process whose pid
// file this launcher wrote and whose program is still the engine.
func (l ExecLauncher) Reap() int {
	files, _ := filepath.Glob(filepath.Join(l.LogDir, "engine-*.pid"))
	n := 0
	for _, f := range files {
		data, _ := os.ReadFile(f)
		os.Remove(f)
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || pid <= 1 || syscall.Kill(pid, 0) != nil {
			continue
		}
		commandOf := l.commandOf
		if commandOf == nil {
			commandOf = psCommand
		}
		out, err := commandOf(pid)
		if err != nil || !strings.Contains(out, l.Path) {
			continue
		}
		if syscall.Kill(-pid, syscall.SIGTERM) == nil || syscall.Kill(pid, syscall.SIGTERM) == nil {
			n++
		}
	}
	return n
}

// cappedFile is a log file that starts over (keeping one previous file)
// when it reaches its cap.
type cappedFile struct {
	mu   sync.Mutex
	path string
	cap  int64
	f    *os.File
	n    int64
}

func openCapped(path string, capBytes int64) (*cappedFile, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	fi, _ := f.Stat()
	return &cappedFile{path: path, cap: capBytes, f: f, n: fi.Size()}, nil
}

func (c *cappedFile) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.f == nil {
		return len(p), nil
	}
	if c.n+int64(len(p)) > c.cap {
		c.f.Close()
		os.Rename(c.path, c.path+".1")
		f, err := os.OpenFile(c.path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			c.f = nil
			return len(p), nil
		}
		c.f, c.n = f, 0
	}
	if int64(len(p)) > c.cap {
		p = p[len(p)-int(c.cap):]
	}
	n, err := c.f.Write(p)
	c.n += int64(n)
	return n, err
}

func (c *cappedFile) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.f == nil {
		return nil
	}
	err := c.f.Close()
	c.f = nil
	return err
}

// engine supervises one model's process: fetch the file, start, wait for
// health, restart with backoff when it dies, stop when unloaded.
type engine struct {
	name, sha string
	size      int64
	context   int // tokens per request

	mu    sync.Mutex
	state string
	err   string
	port  int

	cancel context.CancelFunc
	done   chan struct{}
}

func (e *engine) status() wire.ModelStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	return wire.ModelStatus{Name: e.name, SHA256: e.sha, State: e.state, Error: e.err, Context: e.context}
}

func (e *engine) set(state, errText string, port int) {
	e.mu.Lock()
	e.state, e.err, e.port = state, errText, port
	e.mu.Unlock()
}

// readyPort returns the engine's port when it is ready.
func (e *engine) readyPort() (int, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.port, e.state == wire.StateReady
}

// supervise runs until ctx ends. fetch makes the model file available.
func (e *engine) supervise(ctx context.Context, a *Agent) {
	defer close(e.done)
	e.set(wire.StateFetching, "", 0)
	path, release, err := a.cache.Ensure(ctx, e.name, e.sha, e.size)
	if err != nil {
		if ctx.Err() == nil {
			a.log.Warn("agent: model fetch failed", "model", e.name, "error", err)
			e.set(wire.StateFailed, err.Error(), 0)
			a.kickHeartbeat()
		}
		return
	}
	defer release()
	backoff := time.Second
	failures := 0
	for ctx.Err() == nil {
		port, err := FreePort(a.o.EnginePorts[0], a.o.EnginePorts[1])
		if err != nil {
			e.set(wire.StateFailed, err.Error(), 0)
			return
		}
		e.set(wire.StateLoading, "", 0)
		a.kickHeartbeat()
		proc, err := a.launcher.Launch(EngineSpec{Model: e.name, Path: path, Port: port, Slots: a.o.Slots, Context: e.context})
		if err == nil {
			healthy := e.run(ctx, a, proc, port)
			proc.Stop()
			if ctx.Err() != nil {
				return
			}
			if healthy {
				failures, backoff = 0, time.Second
			}
			err = errors.New("engine exited")
		}
		failures++
		a.log.Warn("agent: engine stopped; restarting", "model", e.name, "error", err, "backoff", backoff)
		if failures >= a.o.MaxEngineFailures {
			e.set(wire.StateFailed, "engine failed to start "+fmt.Sprint(failures)+" times", 0)
			a.kickHeartbeat()
			return
		}
		e.set(wire.StateLoading, "", 0)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// run waits for the process to become healthy, then watches it. It
// reports whether the engine was ever healthy.
func (e *engine) run(ctx context.Context, a *Agent, proc Process, port int) bool {
	url := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	client := &http.Client{Timeout: 2 * time.Second}
	healthy := func() bool {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}
	deadline := time.Now().Add(a.o.LoadTimeout)
	for !healthy() {
		select {
		case <-ctx.Done():
			return false
		case <-proc.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return false
		}
	}
	e.set(wire.StateReady, "", port)
	a.log.Info("agent: model ready", "model", e.name, "port", port)
	a.kickHeartbeat()
	misses := 0
	t := time.NewTicker(a.o.HealthEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return true
		case <-proc.Done():
			e.set(wire.StateLoading, "", 0)
			a.kickHeartbeat()
			return true
		case <-t.C:
			if healthy() {
				misses = 0
				continue
			}
			if misses++; misses >= 3 {
				e.set(wire.StateLoading, "", 0)
				a.kickHeartbeat()
				return true
			}
		}
	}
}

// FreePort finds a free loopback port in [lo, hi], or any free port when
// lo is 0.
func FreePort(lo, hi int) (int, error) {
	if lo <= 0 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port, nil
	}
	n := hi - lo + 1
	start := rand.IntN(n)
	for i := range n {
		port := lo + (start+i)%n
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			l.Close()
			return port, nil
		}
	}
	return 0, fmt.Errorf("no free port in %d-%d", lo, hi)
}

// InProcessLauncher runs an http.Handler per model in this process, for
// tests: New builds the handler for a model.
type InProcessLauncher struct {
	New func(spec EngineSpec) http.Handler
	Log *slog.Logger
}

type inProc struct {
	srv  *http.Server
	done chan struct{}
}

func (p *inProc) Done() <-chan struct{} { return p.done }
func (p *inProc) Stop() {
	p.srv.Close()
	<-p.done
}

// Launch implements Launcher.
func (l InProcessLauncher) Launch(spec EngineSpec) (Process, error) {
	if _, err := os.Stat(spec.Path); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", spec.Port))
	if err != nil {
		return nil, err
	}
	p := &inProc{srv: &http.Server{Handler: l.New(spec)}, done: make(chan struct{})}
	go func() {
		p.srv.Serve(ln)
		close(p.done)
	}()
	return p, nil
}
