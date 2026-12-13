package sandbox

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var sysPath = []string{"/usr/bin", "/bin"}

func macOS(t *testing.T) Runner {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("the macOS sandbox runner needs darwin")
	}
	if os.Getenv("SONGBIRD_IN_SANDBOX") != "" {
		t.Skip("already inside a sandbox; sandbox-exec cannot nest")
	}
	r, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func spec(t *testing.T, args ...string) Spec {
	t.Helper()
	root := t.TempDir()
	return Spec{Root: root, Dir: root, Args: args, Path: sysPath, Timeout: 20 * time.Second}
}

// listen starts a loopback HTTP server, as a target the sandboxed command
// must not be able to reach.
func listen(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

func curl(url string) []string {
	return []string{"curl", "-sf", "-o", "/dev/null", "--max-time", "3", url}
}

func TestMacOSDeniesNetwork(t *testing.T) {
	r := macOS(t)
	addr := listen(t)
	// Control: the same command outside the sandbox reaches the listener.
	if res := (Unsafe{}).Run(context.Background(), spec(t, curl("http://"+addr+"/")...)); !res.OK() {
		t.Fatalf("control run could not reach the loopback listener: %+v %s", res, res.Output)
	}
	if res := r.Run(context.Background(), spec(t, curl("http://"+addr+"/")...)); res.OK() {
		t.Fatalf("sandboxed command reached the loopback listener: %+v", res)
	}
	// A public address: refused by the kernel before any packet leaves.
	if res := r.Run(context.Background(), spec(t, curl("http://1.1.1.1/")...)); res.OK() {
		t.Fatalf("sandboxed command reached a public address: %+v", res)
	}
}

func TestMacOSLoopbackOptIn(t *testing.T) {
	macOS(t)
	addr := listen(t)
	r := MacOS{AllowLoopback: true}
	if res := r.Run(context.Background(), spec(t, curl("http://"+addr+"/")...)); !res.OK() {
		t.Fatalf("loopback opt-in did not allow loopback: %+v %s", res, res.Output)
	}
}

func TestMacOSConfinesWrites(t *testing.T) {
	r := macOS(t)
	s := spec(t, "sh", "-c", `echo inside > "$IN" && echo outside > "$OUT"`)
	outside := filepath.Join(t.TempDir(), "escaped")
	s.Env = []string{"IN=" + filepath.Join(s.Root, "ok"), "OUT=" + outside}
	res := r.Run(context.Background(), s)
	if res.OK() {
		t.Fatalf("write outside the root succeeded: %s", res.Output)
	}
	if _, err := os.Stat(filepath.Join(s.Root, "ok")); err != nil {
		t.Fatalf("write inside the root failed: %v (%s)", err, res.Output)
	}
	if _, err := os.Stat(outside); err == nil {
		t.Fatal("file outside the root exists")
	}
}

func TestMacOSHidesHome(t *testing.T) {
	r := macOS(t)
	home := homeDir()
	var target string
	for _, name := range []string{".zshrc", ".bashrc", ".profile", ".gitconfig"} {
		if _, err := os.Stat(filepath.Join(home, name)); err == nil {
			target = filepath.Join(home, name)
			break
		}
	}
	if target == "" {
		t.Skip("no readable dotfile in the home directory to try")
	}
	if res := r.Run(context.Background(), spec(t, "cat", target)); res.OK() {
		t.Fatal("sandboxed command read a file in the home directory")
	}
}

func TestTimeoutKillsProcessGroup(t *testing.T) {
	for _, r := range []Runner{Unsafe{}, maybeMac()} {
		if r == nil {
			continue
		}
		s := spec(t, "sh", "-c", "sleep 30 & sleep 30")
		s.Timeout = 500 * time.Millisecond
		start := time.Now()
		res := r.Run(context.Background(), s)
		if !res.TimedOut {
			t.Fatalf("%s: not timed out: %+v", r.Name(), res)
		}
		if d := time.Since(start); d > 8*time.Second {
			t.Fatalf("%s: took %v; the background child kept the run alive", r.Name(), d)
		}
	}
}

func maybeMac() Runner {
	if runtime.GOOS != "darwin" || os.Getenv("SONGBIRD_IN_SANDBOX") != "" {
		return nil
	}
	return MacOS{}
}

func TestOutputCapAndCleanEnv(t *testing.T) {
	t.Setenv("SONGBIRD_SECRET_FOR_TEST", "leak")
	s := spec(t, "sh", "-c", `env; i=0; while [ $i -lt 5000 ]; do echo xxxxxxxxxxxxxxxx; i=$((i+1)); done`)
	s.OutputCap = 1000
	res := Unsafe{}.Run(context.Background(), s)
	if !res.Truncated || len(res.Output) != 1000 {
		t.Fatalf("cap: truncated=%v len=%d", res.Truncated, len(res.Output))
	}
	if strings.Contains(string(res.Output), "SONGBIRD_SECRET_FOR_TEST") {
		t.Fatal("the caller's environment leaked into the command")
	}
	if !strings.Contains(string(res.Output), "HOME="+s.Root) {
		t.Fatalf("HOME is not inside the root: %s", res.Output)
	}
}

func TestSpecChecks(t *testing.T) {
	r := Unsafe{}
	if res := r.Run(context.Background(), Spec{Root: "rel", Dir: "rel", Args: []string{"true"}}); res.Err == nil {
		t.Fatal("relative root accepted")
	}
	root := t.TempDir()
	if res := r.Run(context.Background(), Spec{Root: root, Dir: "/", Args: []string{"true"}, Path: sysPath}); res.Err == nil {
		t.Fatal("working directory outside the root accepted")
	}
	if res := r.Run(context.Background(), Spec{Root: root, Dir: root, Args: []string{"no-such-tool"}, Path: sysPath}); res.Err == nil {
		t.Fatal("missing tool accepted")
	}
	if res := r.Run(context.Background(), Spec{Root: root, Dir: root, Args: []string{"false"}, Path: sysPath}); res.OK() || res.ExitCode != 1 {
		t.Fatalf("exit code: %+v", res)
	}
}

func TestSafeReadPath(t *testing.T) {
	home := "/home/someone"
	for p, want := range map[string]bool{
		"/home/someone":            false,
		"/home":                    false,
		"/":                        false,
		"relative":                 false,
		"/home/someone/go/pkg/mod": true,
		"/opt/tools":               true,
	} {
		if got := safeReadPath(p, home); got != want {
			t.Errorf("safeReadPath(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestNewUnsafe(t *testing.T) {
	r, err := New(Options{Unsafe: true})
	if err != nil || r.Name() != "unsafe-no-sandbox" {
		t.Fatalf("%v %v", r, err)
	}
}

func TestRejectedIsAnError(t *testing.T) {
	r := rejected(Result{ExitCode: 65, Output: []byte("sandbox-exec: syntax error in profile\nmore")})
	if r.Err == nil || !strings.Contains(r.Err.Error(), "syntax error in profile") {
		t.Fatalf("%+v", r)
	}
	if r := rejected(Result{ExitCode: 1, Output: []byte("--- FAIL: TestX")}); r.Err != nil {
		t.Fatal("a test failure became an error")
	}
}
