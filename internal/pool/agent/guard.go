package agent

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// An engine can hold gigabytes on someone's laptop, so it must not outlive
// its agent. Each engine runs in its own process group, and beside it runs a
// guard: a small child (the same binary in a hidden mode) that holds the
// read end of a pipe whose write end only the agent has. When the agent
// ends, however it ends (SIGKILL included), the pipe closes and the guard
// stops the engine's process group. Clean-up at the agent's next start
// (Reap) is the second line of defence.

// GuardCommand builds the command that guards process group pgid; it is
// given the pipe as its standard input.
type GuardCommand func(pgid int) *exec.Cmd

// RunGuard is the guard's whole program: wait for in to close, then stop
// process group pgid (SIGTERM, then SIGKILL after grace). Interrupts from a
// terminal are ignored: the guard ends only when its agent has.
func RunGuard(in io.Reader, pgid int, grace time.Duration, log io.Writer) int {
	if pgid <= 1 {
		fmt.Fprintln(log, "engine guard: bad process group", pgid)
		return 2
	}
	signal.Ignore(syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	io.Copy(io.Discard, in) // returns when the agent closes the pipe or dies
	if syscall.Kill(-pgid, 0) != nil {
		return 0 // the engine is already gone
	}
	fmt.Fprintf(log, "engine guard: agent gone; stopping engine process group %d\n", pgid)
	syscall.Kill(-pgid, syscall.SIGTERM)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if syscall.Kill(-pgid, 0) != nil {
			return 0
		}
		time.Sleep(50 * time.Millisecond)
	}
	syscall.Kill(-pgid, syscall.SIGKILL)
	return 0
}

// guard is a running guard for one engine.
type guard struct {
	cmd *exec.Cmd
	w   *os.File
}

// startGuard starts a guard for process group pgid. Its output goes
// straight to logPath (a file, not a pipe through the agent: a pipe would
// break when the agent dies, and the write would end the guard).
func startGuard(mk GuardCommand, pgid int, logPath string) (*guard, error) {
	lf, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer lf.Close()
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := mk(pgid)
	cmd.Stdin = r
	cmd.Stdout, cmd.Stderr = lf, lf
	// Its own process group, so a terminal's Ctrl-C does not reach it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	r.Close() // only the guard holds the read end
	if err != nil {
		w.Close()
		return nil, err
	}
	return &guard{cmd: cmd, w: w}, nil
}

// release lets the guard go once the engine has ended.
func (g *guard) release() {
	g.w.Close()
	g.cmd.Wait()
}
