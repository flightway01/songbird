// Package sandbox runs untrusted commands (a repository's tests with model
// code inside) in a throwaway directory.
//
// Every Runner gives the same baseline: a clean environment (no inherited
// variables, so no credentials leak in), HOME and TMPDIR inside the
// throwaway root, a wall-clock timeout after which the whole process group
// is killed, and a cap on the output kept. The macOS runner adds kernel
// enforcement through sandbox-exec: no network at all, writes only inside
// the root, and no reads of the user's home directory except paths the
// caller names (toolchains, the read-only module cache).
//
// Linux isolation (namespaces or a container) is a later phase. On Linux
// only the unsafe runner exists, and it is refused unless the operator asks
// for it explicitly.
package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Spec is one command to run.
type Spec struct {
	// Root is the throwaway directory. It is the only place the command may
	// write. It must exist and be absolute.
	Root string
	// Dir is the working directory, inside Root.
	Dir string
	// Args is the command and its arguments. Args[0] is looked up on Path.
	Args []string
	// Env holds extra KEY=VALUE pairs on top of the clean base.
	Env []string
	// ReadPaths are extra directories the command may read even though they
	// sit inside the user's home directory (a toolchain, a module cache).
	ReadPaths []string
	// Path is the search path given to the command.
	Path []string
	// Timeout is the wall-clock limit. Zero means one minute.
	Timeout time.Duration
	// OutputCap is how many bytes of combined output are kept. Zero means 64 KiB.
	OutputCap int
}

// Result is what happened.
type Result struct {
	ExitCode  int
	Output    []byte
	Truncated bool
	TimedOut  bool
	Duration  time.Duration
	// Err is set when the command could not be started at all.
	Err error
}

// OK reports whether the command ran to completion with exit code 0.
func (r Result) OK() bool { return r.Err == nil && !r.TimedOut && r.ExitCode == 0 }

// Runner runs a Spec.
type Runner interface {
	Run(ctx context.Context, s Spec) Result
	// Name says which isolation is in force, for the record.
	Name() string
}

// Options configure New.
type Options struct {
	// Unsafe selects the runner without kernel isolation. The caller must
	// have printed a warning; New does not.
	Unsafe bool
	// AllowLoopback lets the command use 127.0.0.1 (tests that start a local
	// server). It also lets it reach any other service on this machine, so it
	// is off by default.
	AllowLoopback bool
}

// ErrNoSandbox is returned when no isolating runner exists on this system.
var ErrNoSandbox = errors.New("no sandbox runner for this operating system yet (Linux isolation is a later phase); " +
	"use --unsafe-no-sandbox only on a machine and repository you trust")

const sandboxExec = "/usr/bin/sandbox-exec"

// New returns the isolating runner for this system, or the unsafe runner
// when asked for.
func New(o Options) (Runner, error) {
	if o.Unsafe {
		return Unsafe{}, nil
	}
	if runtime.GOOS == "darwin" {
		if _, err := os.Stat(sandboxExec); err != nil {
			return nil, fmt.Errorf("%s not found: %w", sandboxExec, err)
		}
		return MacOS{AllowLoopback: o.AllowLoopback}, nil
	}
	return nil, ErrNoSandbox
}

// MacOS runs commands under /usr/bin/sandbox-exec.
type MacOS struct {
	AllowLoopback bool
}

// Name implements Runner.
func (m MacOS) Name() string {
	if m.AllowLoopback {
		return "macos-sandbox-exec+loopback"
	}
	return "macos-sandbox-exec"
}

// Profile returns the sandbox profile and its parameters for s. Paths are
// passed as parameters, never pasted into the profile text, so no path can
// change the profile's meaning.
func (m MacOS) Profile(s Spec) (string, []string) {
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n")
	b.WriteString("(deny network*)\n")
	if m.AllowLoopback {
		b.WriteString("(allow network* (local ip \"localhost:*\"))\n")
		b.WriteString("(allow network-outbound (remote ip \"localhost:*\"))\n")
	}
	b.WriteString("(deny file-write*)\n")
	b.WriteString("(allow file-write* (subpath (param \"ROOT\")) (literal \"/dev/null\") (literal \"/dev/zero\") (literal \"/dev/tty\") (regex #\"^/dev/fd/\"))\n")
	params := []string{"-D", "ROOT=" + s.Root}
	if home := homeDir(); home != "" {
		b.WriteString("(deny file-read-data (subpath (param \"HOME\")))\n")
		params = append(params, "-D", "HOME="+home)
		b.WriteString("(allow file-read-data (subpath (param \"ROOT\"))")
		for i, p := range s.ReadPaths {
			if !safeReadPath(p, home) {
				continue
			}
			name := fmt.Sprintf("READ%d", i)
			fmt.Fprintf(&b, " (subpath (param %q))", name)
			params = append(params, "-D", name+"="+p)
		}
		b.WriteString(")\n")
	}
	return b.String(), params
}

// Run implements Runner.
func (m MacOS) Run(ctx context.Context, s Spec) Result {
	if err := check(s); err != nil {
		return Result{Err: err}
	}
	s = resolve(s)
	prof, params := m.Profile(s)
	args := append([]string{"-p", prof}, params...)
	bin, err := lookPath(s.Args[0], s.Path)
	if err != nil {
		return Result{Err: err}
	}
	args = append(args, bin)
	args = append(args, s.Args[1:]...)
	return rejected(run(ctx, s, sandboxExec, args))
}

// rejected turns sandbox-exec's own failure (a profile it refused, a
// command it could not start) into an error, so it is never mistaken for
// the command's tests failing.
func rejected(r Result) Result {
	if r.Err == nil && r.ExitCode != 0 && bytes.HasPrefix(r.Output, []byte("sandbox-exec:")) {
		line, _, _ := bytes.Cut(r.Output, []byte("\n"))
		r.Err = fmt.Errorf("sandbox refused to run the command: %s", line)
	}
	return r
}

// Unsafe runs commands with a clean environment, a timeout and a process
// group kill, but no kernel isolation: the command can reach the network
// and write anywhere the user can.
type Unsafe struct{}

// Name implements Runner.
func (Unsafe) Name() string { return "unsafe-no-sandbox" }

// Run implements Runner.
func (Unsafe) Run(ctx context.Context, s Spec) Result {
	if err := check(s); err != nil {
		return Result{Err: err}
	}
	bin, err := lookPath(s.Args[0], s.Path)
	if err != nil {
		return Result{Err: err}
	}
	return run(ctx, s, bin, s.Args[1:])
}

func check(s Spec) error {
	if len(s.Args) == 0 {
		return errors.New("sandbox: no command")
	}
	if !filepath.IsAbs(s.Root) {
		return fmt.Errorf("sandbox: root %q is not absolute", s.Root)
	}
	rel, err := filepath.Rel(s.Root, s.Dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("sandbox: working directory %q is outside root %q", s.Dir, s.Root)
	}
	return nil
}

// lookPath finds name on the given path only, never on the caller's PATH.
func lookPath(name string, path []string) (string, error) {
	if filepath.IsAbs(name) {
		return name, nil
	}
	for _, d := range path {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("sandbox: %q not found on the sandbox path", name)
}

// safeReadPath refuses a read exception that would open the whole home
// directory (a tool installed directly in it, for example).
func safeReadPath(p, home string) bool {
	if !filepath.IsAbs(p) {
		return false
	}
	rel, err := filepath.Rel(p, home)
	return err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolve turns every path in s into its real path: the kernel checks real
// paths, and /tmp, for one, is a symlink on macOS.
func resolve(s Spec) Spec {
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return p
	}
	s.Root = real(s.Root)
	s.Dir = real(s.Dir)
	rp := make([]string, 0, len(s.ReadPaths))
	for _, p := range s.ReadPaths {
		rp = append(rp, real(p))
	}
	s.ReadPaths = rp
	return s
}

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	if r, err := filepath.EvalSymlinks(h); err == nil {
		return r
	}
	return h
}

// BaseEnv is the whole environment a sandboxed command starts with, before
// Spec.Env.
func BaseEnv(s Spec) []string {
	tmp := filepath.Join(s.Root, "tmp")
	return []string{
		"PATH=" + strings.Join(s.Path, string(os.PathListSeparator)),
		"HOME=" + tmp,
		"TMPDIR=" + tmp,
		"LANG=C",
		"LC_ALL=C",
		"NO_COLOR=1",
	}
}

func run(ctx context.Context, s Spec, bin string, args []string) Result {
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = time.Minute
	}
	limit := s.OutputCap
	if limit <= 0 {
		limit = 64 << 10
	}
	if err := os.MkdirAll(filepath.Join(s.Root, "tmp"), 0o700); err != nil {
		return Result{Err: err}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = s.Dir
	cmd.Env = append(BaseEnv(s), s.Env...)
	out := &capped{limit: limit}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		// The whole group: go test and node --test start children.
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second
	start := time.Now()
	err := cmd.Run()
	res := Result{Duration: time.Since(start)}
	if cmd.Process != nil {
		// Anything left in the group after the leader exits goes too.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	res.Output, res.Truncated = out.bytes()
	if ctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		res.ExitCode = -1
		return res
	}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.ExitCode = ee.ExitCode()
	case errors.Is(err, exec.ErrWaitDelay):
	default:
		res.Err = err
		res.ExitCode = -1
	}
	return res
}

// capped keeps the first limit bytes written and drops the rest.
type capped struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	room := c.limit - c.buf.Len()
	if room <= 0 {
		c.truncated = c.truncated || len(p) > 0
		return len(p), nil
	}
	if len(p) > room {
		c.buf.Write(p[:room])
		c.truncated = true
		return len(p), nil
	}
	c.buf.Write(p)
	return len(p), nil
}

func (c *capped) bytes() ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.buf.Bytes()), c.truncated
}

// ToolDir returns the real directory holding a tool, following symlinks, so
// it can be put on Spec.Path and Spec.ReadPaths. The second result is the
// tool's install prefix (the parent of its bin directory), which must be
// readable for the tool to load its own libraries.
func ToolDir(name string) (dir, prefix string, err error) {
	p, err := exec.LookPath(name)
	if err != nil {
		return "", "", err
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	if !filepath.IsAbs(p) {
		if p, err = filepath.Abs(p); err != nil {
			return "", "", err
		}
	}
	dir = filepath.Dir(p)
	return dir, filepath.Dir(dir), nil
}
