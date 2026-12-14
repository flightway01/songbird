package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/pool/wire"
)

func blob(n int) ([]byte, string) {
	b := make([]byte, n)
	rand.Read(b)
	s := sha256.Sum256(b)
	return b, hex.EncodeToString(s[:])
}

// server serves files by hash from memory, with ranges. cut, when > 0,
// breaks the first answer off after that many bytes.
type server struct {
	mu      sync.Mutex
	files   map[string][]byte
	cut     int
	offsets []int64
}

type brokenBody struct {
	r io.Reader
}

func (b *brokenBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		return n, errors.New("connection reset")
	}
	return n, err
}
func (b *brokenBody) Close() error { return nil }

func (s *server) fetch(_ context.Context, sha string, offset int64) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offsets = append(s.offsets, offset)
	data, ok := s.files[sha]
	if !ok {
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	status := 200
	if offset > 0 {
		status = 206
		data = data[offset:]
	}
	if s.cut > 0 {
		cut := s.cut
		s.cut = 0
		return &http.Response{StatusCode: status, Body: &brokenBody{r: bytes.NewReader(data[:cut])}}, nil
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(data))}, nil
}

func newCache(t *testing.T, s *server, budget int64, seeds ...string) *Cache {
	return &Cache{Dir: filepath.Join(t.TempDir(), "cache"), Budget: budget, Seeds: seeds, Fetch: s.fetch, Log: slog.New(slog.DiscardHandler)}
}

func TestCacheResumesAfterInterruptedDownload(t *testing.T) {
	data, sha := blob(10000)
	s := &server{files: map[string][]byte{sha: data}, cut: 4000}
	c := newCache(t, s, 0)
	ctx := context.Background()
	if _, _, err := c.Ensure(ctx, "m", sha, 10000); err == nil {
		t.Fatal("broken download reported success")
	}
	fi, err := os.Stat(filepath.Join(c.Dir, sha+".partial"))
	if err != nil || fi.Size() != 4000 {
		t.Fatalf("partial = %v %v", fi, err)
	}
	p, release, err := c.Ensure(ctx, "m", sha, 10000)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	got, _ := os.ReadFile(p)
	if !bytes.Equal(got, data) {
		t.Fatal("resumed file differs")
	}
	if len(s.offsets) != 2 || s.offsets[1] != 4000 {
		t.Fatalf("offsets = %v, want a resume from 4000", s.offsets)
	}
	// A second Ensure uses the cache.
	if _, r, err := c.Ensure(ctx, "m", sha, 10000); err != nil || len(s.offsets) != 2 {
		t.Fatalf("cached: %v %v", err, s.offsets)
	} else {
		r()
	}
}

func TestCacheRejectsHashMismatch(t *testing.T) {
	_, sha := blob(1000)
	wrong, _ := blob(1000)
	s := &server{files: map[string][]byte{sha: wrong}}
	c := newCache(t, s, 0)
	_, _, err := c.Ensure(context.Background(), "m", sha, 1000)
	if !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("err = %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(c.Dir, "*")); len(left) != 0 {
		t.Fatalf("bad bytes kept: %v", left)
	}
	if _, _, err := c.Ensure(context.Background(), "m", "nothex", 1); err == nil {
		t.Error("bad hash accepted")
	}
}

func TestCacheEvictsLeastRecentlyUsedWithinBudget(t *testing.T) {
	s := &server{files: map[string][]byte{}}
	var shas []string
	for range 4 {
		d, sha := blob(1000)
		s.files[sha] = d
		shas = append(shas, sha)
	}
	c := newCache(t, s, 3000)
	ctx := context.Background()
	var releases []func()
	for i, sha := range shas[:3] {
		_, r, err := c.Ensure(ctx, "m", sha, 1000)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, r)
		old := time.Now().Add(time.Duration(i-10) * time.Minute)
		os.Chtimes(filepath.Join(c.Dir, sha), old, old)
	}
	// All three are in use: nothing can go, so the fourth does not fit.
	if _, _, err := c.Ensure(ctx, "m", shas[3], 1000); err == nil {
		t.Fatal("budget exceeded while every file was in use")
	}
	for _, r := range releases {
		r()
	}
	// Use the oldest again so the second-oldest is the one evicted.
	_, r, _ := c.Ensure(ctx, "m", shas[0], 1000)
	r()
	if _, r, err := c.Ensure(ctx, "m", shas[3], 1000); err != nil {
		t.Fatal(err)
	} else {
		r()
	}
	var total int64
	present := map[string]bool{}
	entries, _ := os.ReadDir(c.Dir)
	for _, e := range entries {
		fi, _ := e.Info()
		total += fi.Size()
		present[e.Name()] = true
	}
	if total > 3000 || present[shas[1]] || !present[shas[0]] || !present[shas[3]] {
		t.Fatalf("after eviction: total %d, present %v", total, present)
	}
	big, bigSha := blob(5000)
	s.files[bigSha] = big
	if _, _, err := c.Ensure(ctx, "m", bigSha, 5000); err == nil {
		t.Error("model bigger than the budget accepted")
	}
}

func TestCacheUsesSeedsOnlyWhenTheHashMatches(t *testing.T) {
	data, sha := blob(2000)
	seedDir := t.TempDir()
	elsewhere := filepath.Join(t.TempDir(), "real.gguf")
	os.WriteFile(elsewhere, data, 0o400)
	os.Symlink(elsewhere, filepath.Join(seedDir, "link.gguf")) // a link, never a copy
	badData, badSha := blob(2000)
	os.WriteFile(filepath.Join(seedDir, "bad.gguf"), []byte("tampered"), 0o600)
	s := &server{files: map[string][]byte{badSha: badData}}
	c := newCache(t, s, 0, seedDir)
	p, _, err := c.Ensure(context.Background(), "m", sha, 2000)
	if err != nil || p != filepath.Join(seedDir, "link.gguf") || len(s.offsets) != 0 {
		t.Fatalf("seed not used: %q %v %v", p, err, s.offsets)
	}
	// The tampered seed file does not match badSha, so it is fetched.
	p, _, err = c.Ensure(context.Background(), "m", badSha, 2000)
	if err != nil || strings.HasPrefix(p, seedDir) || len(s.offsets) != 1 {
		t.Fatalf("tampered seed used: %q %v", p, err)
	}
}

func testAgent(t *testing.T) *Agent {
	o := Options{}
	o.defaults()
	return &Agent{o: o, log: slog.New(slog.DiscardHandler), engines: map[string]*engine{}, reqs: map[*int]context.CancelFunc{},
		engineTransport: &http.Transport{}, hbWake: make(chan struct{}, 1)}
}

func TestProxyReachesOnlyTheModelEndpoints(t *testing.T) {
	port, err := FreePort(18380, 18399)
	if err != nil {
		t.Fatal(err)
	}
	eng := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "engine saw %s %s auth=%q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
	}))
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	eng.Listener.Close()
	eng.Listener = ln
	eng.Start()
	defer eng.Close()
	a := testAgent(t)
	a.available = true
	a.engines["m1"] = &engine{name: "m1", state: wire.StateReady, port: port}
	h := a.proxyHandler()

	do := func(method, path, model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(`{"model":"x"}`))
		req.Header.Set(wire.HeaderModel, model)
		req.Header.Set("Authorization", "Bearer should-not-pass")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	for _, p := range []string{"/health", "/props", "/slots", "/v1/models", "/metrics", "/v1/chat/completions/../../health", "/"} {
		if w := do(http.MethodPost, p, "m1"); w.Code != http.StatusNotFound {
			t.Errorf("POST %s: %d %q", p, w.Code, w.Body.String())
		}
	}
	if w := do(http.MethodGet, "/v1/chat/completions", "m1"); w.Code != http.StatusNotFound {
		t.Errorf("GET allowed: %d", w.Code)
	}
	w := do(http.MethodPost, "/v1/chat/completions", "m1")
	if w.Code != 200 || w.Body.String() != `engine saw POST /v1/chat/completions auth=""` {
		t.Errorf("chat: %d %q", w.Code, w.Body.String())
	}
	if w := do(http.MethodPost, "/v1/chat/completions", "other"); w.Code != 503 || w.Header().Get(wire.HeaderRefused) == "" {
		t.Errorf("unloaded model: %d %v", w.Code, w.Header())
	}
	a.draining = true
	if w := do(http.MethodPost, "/v1/chat/completions", "m1"); w.Code != 503 || w.Header().Get(wire.HeaderRefused) == "" {
		t.Errorf("draining: %d", w.Code)
	}
}

func TestCourtesyRules(t *testing.T) {
	var p Presence
	a := testAgent(t)
	a.st = State{Class: wire.ClassLaptop}
	a.o.IdleAfter = time.Minute
	a.o.DrainLimit = time.Hour
	a.o.Presence = func() Presence { return p }
	cases := []struct {
		p    Presence
		want bool
	}{
		{Presence{IdleSeconds: 3600}, true},
		{Presence{IdleSeconds: 3600, OnBattery: true}, false},
		{Presence{IdleSeconds: 5}, false},
		{Presence{IdleSeconds: -1}, false},
	}
	for _, c := range cases {
		a.available, a.draining = false, false
		p = c.p
		a.courtesy()
		if a.available != c.want {
			t.Errorf("%+v: available = %v", c.p, a.available)
		}
	}
	// Person returns with work in flight: draining until it finishes.
	p = Presence{IdleSeconds: 3600}
	a.available, a.draining = false, false
	a.courtesy()
	cancelled := false
	a.reqs[new(int)] = func() { cancelled = true }
	a.inFlight = 1
	a.engines["m1"] = &engine{name: "m1", cancel: func() {}}
	p = Presence{IdleSeconds: 0}
	a.courtesy()
	if a.available || !a.draining || len(a.engines) != 1 {
		t.Fatalf("not draining: avail %v draining %v engines %d", a.available, a.draining, len(a.engines))
	}
	a.o.DrainLimit = 0
	a.drainFrom = time.Now().Add(-time.Second)
	a.courtesy()
	if a.draining || len(a.engines) != 0 || !cancelled {
		t.Fatalf("drain limit did not unload: draining %v engines %d cancelled %v", a.draining, len(a.engines), cancelled)
	}
	// Servers always serve.
	a.st.Class = wire.ClassServer
	a.courtesy()
	if !a.available {
		t.Error("server not available")
	}
}

func TestCappedLogAndFilePresence(t *testing.T) {
	dir := t.TempDir()
	f, err := openCapped(filepath.Join(dir, "e.log"), 100)
	if err != nil {
		t.Fatal(err)
	}
	for range 30 {
		f.Write([]byte("0123456789"))
	}
	f.Write(bytes.Repeat([]byte("x"), 500))
	f.Close()
	for _, n := range []string{"e.log", "e.log.1"} {
		if fi, err := os.Stat(filepath.Join(dir, n)); err != nil || fi.Size() > 100 {
			t.Errorf("%s: %v %v", n, fi, err)
		}
	}
	pf := filepath.Join(dir, "presence")
	read := FilePresence(pf)
	if p := read(); p.IdleSeconds < 1000 || p.OnBattery {
		t.Errorf("missing file: %+v", p)
	}
	os.WriteFile(pf, []byte("active\n"), 0o600)
	if p := read(); p.IdleSeconds != 0 {
		t.Errorf("active: %+v", p)
	}
	os.WriteFile(pf, []byte("battery"), 0o600)
	if p := read(); !p.OnBattery {
		t.Errorf("battery: %+v", p)
	}
	if h := DetectHardware(); h.Cores <= 0 || h.OS == "" {
		t.Errorf("hardware: %+v", h)
	}
	FreeMemory()
	SystemPresence()
}

func TestFreePortStaysInRange(t *testing.T) {
	for range 5 {
		p, err := FreePort(18390, 18399)
		if err != nil || p < 18390 || p > 18399 {
			t.Fatalf("port %d %v", p, err)
		}
	}
}

func TestReapStopsEnginesLeftByADeadAgent(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-engine")
	os.WriteFile(script, []byte("#!/bin/sh\ntrap 'kill $!; exit 0' TERM\nsleep 30 &\nwait\n"), 0o700)
	model := filepath.Join(dir, "m.gguf")
	os.WriteFile(model, []byte("x"), 0o600)
	l := ExecLauncher{Path: script, LogDir: filepath.Join(dir, "logs")}
	p, err := l.Launch(EngineSpec{Model: "m1", Path: model, Port: 18399, Slots: 1})
	if err != nil {
		t.Fatal(err)
	}
	// The agent "dies" here without stopping p. A new launcher reaps it.
	// The engine check reads the command line the launcher started, not
	// ps: ps is a setuid program, which a sandbox (eval build's) refuses.
	started := p.(*execProc).cmd
	commandOf := func(pid int) (string, error) {
		if pid != started.Process.Pid {
			return "", errors.New("no such engine")
		}
		return strings.Join(started.Args, " "), nil
	}
	if n := (ExecLauncher{Path: "/elsewhere/engine", LogDir: l.LogDir, commandOf: commandOf}).Reap(); n != 0 {
		t.Fatalf("reaped a process that is not this launcher's program: %d", n)
	}
	// That reap removed the pid file; write it back as the dead agent left it.
	os.WriteFile(l.pidFile("m1"), []byte(strconv.Itoa(started.Process.Pid)), 0o600)
	if n := (ExecLauncher{Path: script, LogDir: l.LogDir, commandOf: commandOf}).Reap(); n != 1 {
		t.Fatalf("reaped %d", n)
	}
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		p.Stop()
		t.Fatal("engine left running")
	}
	l.commandOf = commandOf
	if n := l.Reap(); n != 0 {
		t.Errorf("second reap stopped %d", n)
	}
}

// An engine that exits while a child of its own still holds its output must
// still count as stopped. Without a bound on the wait, Done would not fire
// until that child exited too.
func TestDoneFiresWhenAChildOutlivesTheEngine(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-engine")
	// The child ignores TERM and inherits the engine's output.
	os.WriteFile(script, []byte("#!/bin/sh\n(trap '' TERM; exec sleep 30) &\ntrap 'exit 0' TERM\nwait\n"), 0o700)
	model := filepath.Join(dir, "m.gguf")
	os.WriteFile(model, []byte("x"), 0o600)
	p, err := ExecLauncher{Path: script, LogDir: filepath.Join(dir, "logs")}.Launch(EngineSpec{Model: "m1", Path: model, Port: 18398, Slots: 1})
	if err != nil {
		t.Fatal(err)
	}
	ep := p.(*execProc)
	defer ep.signal(syscall.SIGKILL)   // the child that ignored TERM
	time.Sleep(300 * time.Millisecond) // let the script set its traps and start the child
	ep.signal(syscall.SIGTERM)
	select {
	case <-p.Done():
	case <-time.After(8 * time.Second):
		t.Fatal("Done did not fire while a child held the engine's output")
	}
}

// The real check asks ps, which a sandbox refuses; run it only outside one.
func TestPSCommandNamesTheProgram(t *testing.T) {
	if os.Getenv("SONGBIRD_IN_SANDBOX") != "" {
		t.Skip("ps is a setuid program, refused in the sandbox")
	}
	out, err := psCommand(os.Getpid())
	if err != nil || !strings.Contains(out, filepath.Base(os.Args[0])) {
		t.Errorf("psCommand: %q %v", out, err)
	}
}

// The engine is started with the model's context at every slot.
func TestEngineGetsContextTimesSlots(t *testing.T) {
	dir := t.TempDir()
	argsOut := filepath.Join(dir, "args")
	script := filepath.Join(dir, "fake-engine")
	os.WriteFile(script, []byte("#!/bin/sh\necho \"$@\" > "+argsOut+"\n"), 0o700)
	model := filepath.Join(dir, "m.gguf")
	os.WriteFile(model, []byte("x"), 0o600)
	l := ExecLauncher{Path: script, LogDir: filepath.Join(dir, "logs"), Args: []string{"--flash-attn"}}
	p, err := l.Launch(EngineSpec{Model: "m1", Path: model, Port: 18398, Slots: 4, Context: 6000})
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	data, _ := os.ReadFile(argsOut)
	if got := string(data); !strings.Contains(got, "--parallel 4 --ctx-size 24000 --flash-attn") {
		t.Fatalf("engine args: %q", got)
	}
}
