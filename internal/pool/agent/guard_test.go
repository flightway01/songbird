package agent

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as the guard and as a stand-in agent process.
func TestMain(m *testing.M) {
	switch os.Getenv("SONGBIRD_AGENT_TEST_MODE") {
	case "guard":
		pgid, _ := strconv.Atoi(os.Getenv("SONGBIRD_GUARD_PGID"))
		os.Exit(RunGuard(os.Stdin, pgid, 2*time.Second, os.Stderr))
	case "agent":
		os.Exit(fakeAgent())
	}
	os.Exit(m.Run())
}

func testGuard(pgid int) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "SONGBIRD_AGENT_TEST_MODE=guard", "SONGBIRD_GUARD_PGID="+strconv.Itoa(pgid))
	return cmd
}

// fakeAgent launches one engine with a guard, prints the engine's pid and
// waits to be killed.
func fakeAgent() int {
	dir := os.Getenv("SONGBIRD_TEST_DIR")
	l := ExecLauncher{Path: filepath.Join(dir, "engine"), LogDir: filepath.Join(dir, "logs"), Guard: testGuard}
	p, err := l.Launch(EngineSpec{Model: "m1", Path: filepath.Join(dir, "m.gguf"), Port: 18397, Slots: 1})
	if err != nil {
		fmt.Println("error", err)
		return 1
	}
	fmt.Println("engine", p.(*execProc).cmd.Process.Pid)
	select {}
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// An agent killed outright (SIGKILL: no chance to clean up) does not leave
// its engine running: the guard stops it within a couple of seconds.
func TestKilledAgentLeavesNoEngine(t *testing.T) {
	dir := t.TempDir()
	// An engine that ignores nothing special but also starts a child of
	// its own, which must go too (the whole process group is stopped).
	os.WriteFile(filepath.Join(dir, "engine"), []byte("#!/bin/sh\nsleep 60 &\nsleep 60\n"), 0o700)
	os.WriteFile(filepath.Join(dir, "m.gguf"), []byte("x"), 0o600)
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "SONGBIRD_AGENT_TEST_MODE=agent", "SONGBIRD_TEST_DIR="+dir)
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	f := strings.Fields(line)
	if len(f) != 2 || f[0] != "engine" {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("fake agent said %q", line)
	}
	pid, _ := strconv.Atoi(f[1])
	t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL) }) // in case the guard failed
	time.Sleep(200 * time.Millisecond)
	if !alive(pid) {
		t.Fatal("engine not running")
	}

	cmd.Process.Signal(syscall.SIGKILL)
	cmd.Wait()
	killedAt := time.Now()
	for syscall.Kill(-pid, 0) == nil {
		if time.Since(killedAt) > 3*time.Second {
			t.Fatal("engine process group still running 3s after its agent was killed")
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("engine and its child gone %s after the agent was killed", time.Since(killedAt).Round(time.Millisecond))
	if data, _ := os.ReadFile(filepath.Join(dir, "logs", "engine-m1.guard.log")); !strings.Contains(string(data), "agent gone") {
		t.Errorf("guard log: %q", data)
	}
}

// A normal stop releases the guard too: nothing is left running.
func TestStoppedEngineReleasesItsGuard(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "engine"), []byte("#!/bin/sh\nexec sleep 60\n"), 0o700)
	os.WriteFile(filepath.Join(dir, "m.gguf"), []byte("x"), 0o600)
	l := ExecLauncher{Path: filepath.Join(dir, "engine"), LogDir: filepath.Join(dir, "logs"), Guard: testGuard}
	p, err := l.Launch(EngineSpec{Model: "m1", Path: filepath.Join(dir, "m.gguf"), Port: 18396, Slots: 1})
	if err != nil {
		t.Fatal(err)
	}
	ep := p.(*execProc)
	pid := ep.cmd.Process.Pid
	p.Stop()
	if alive(pid) {
		t.Error("engine still running")
	}
}
