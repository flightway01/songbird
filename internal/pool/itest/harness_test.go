// Package itest runs a coordinator, several agents with the stand-in
// engine and the real gateway in one test process.
package itest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/backend"
	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/gateway"
	"github.com/flightway01/songbird/internal/keys"
	"github.com/flightway01/songbird/internal/pool/agent"
	"github.com/flightway01/songbird/internal/pool/coord"
	"github.com/flightway01/songbird/internal/pool/standin"
	"github.com/flightway01/songbird/internal/pool/wire"
	"github.com/flightway01/songbird/internal/record"
	"github.com/flightway01/songbird/internal/routing"
	"github.com/flightway01/songbird/internal/store"
)

// Ports: this suite listens only inside 18300-18399.
const (
	portLo, portHi             = 18300, 18339 // coordinator and gateway
	enginePortLo, enginePortHi = 18340, 18399
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	for range 50 {
		p, err := agent.FreePort(portLo, portHi)
		if err != nil {
			t.Fatal(err)
		}
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p)); err == nil {
			return ln
		}
	}
	t.Fatal("no port")
	return nil
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func testPool() config.Pool {
	p := config.DefaultPool()
	p.Enabled = true
	p.HeartbeatInterval = config.Duration(100 * time.Millisecond)
	p.MachineTimeout = config.Duration(time.Second)
	p.CertTTL = config.Duration(time.Hour)
	p.AnswerTimeout = config.Duration(2 * time.Second)
	p.Cooldown = config.Duration(time.Second)
	p.QueueWait = config.Duration(5 * time.Second)
	p.ScaleUpWait = config.Duration(300 * time.Millisecond)
	p.SafetyFactor = 1.2
	p.TunnelKeepAlive = config.Duration(300 * time.Millisecond)
	p.ScaleDownAfter = config.Duration(time.Hour)
	p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 3, MaxReplicas: 3}}
	return p
}

type cluster struct {
	t      *testing.T
	dir    string
	st     *store.SQLite
	co     *coord.Coordinator
	pool   config.Pool
	logs   *syncBuffer
	agents map[string]*node
	sha    string

	gwURL  string
	gwKey  string
	recs   *syncBuffer
	client *http.Client
	stopGW func()
}

type node struct {
	name     string
	a        *agent.Agent
	cancel   context.CancelFunc
	done     chan struct{}
	presence atomic.Value // agent.Presence
	mu       sync.Mutex
	engines  map[string]*standin.Engine
	ports    map[string]int // last port each model's engine was started on
	err      error          // what Run returned
}

// enginePort is the port model's engine was last started on.
func (n *node) enginePort(model string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.ports[model]
}

func (n *node) engine(model string) *standin.Engine {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.engines[model]
}

// baseline fails the test if goroutines do not return to their starting
// count after everything is shut down.
func baseline(t *testing.T) {
	before := runtime.NumGoroutine()
	t.Cleanup(func() {
		deadline := time.Now().Add(10 * time.Second)
		for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if n := runtime.NumGoroutine(); n > before {
			buf := make([]byte, 1<<20)
			buf = buf[:runtime.Stack(buf, true)]
			t.Errorf("goroutines: %d after shutdown, %d before\n%s", n, before, buf)
		}
	})
}

func newCluster(t *testing.T, mutate func(*config.Pool)) *cluster {
	t.Helper()
	baseline(t)
	dir := t.TempDir()
	st, err := store.OpenSQLite(context.Background(), filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	c := &cluster{t: t, dir: dir, st: st, pool: testPool(), logs: &syncBuffer{}, agents: map[string]*node{}}
	if mutate != nil {
		mutate(&c.pool)
	}
	// A small synthetic model file, registered like `songbird models add`.
	c.sha = c.addModel("m1", 4096)
	co, err := coord.Start(context.Background(), coord.Options{Config: c.pool, Store: st, DataDir: filepath.Join(dir, "data"),
		Logger: slog.New(slog.NewTextHandler(c.logs, &slog.HandlerOptions{Level: slog.LevelDebug})), Listener: listen(t)})
	if err != nil {
		t.Fatal(err)
	}
	c.co = co
	t.Cleanup(c.close)
	return c
}

func (c *cluster) addModel(name string, size int) string {
	data := make([]byte, size)
	rand.Read(data)
	p := filepath.Join(c.dir, name+".gguf")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		c.t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	if err := c.st.PutModel(context.Background(), store.Model{Name: name, SHA256: sha, Size: int64(size), Path: p, Created: time.Now()}); err != nil {
		c.t.Fatal(err)
	}
	return sha
}

func (c *cluster) close() {
	if c.stopGW != nil {
		c.stopGW()
	}
	for _, n := range c.agents {
		n.stop()
	}
	c.co.Close()
	c.st.Close()
	if c.t.Failed() {
		c.t.Logf("coordinator log:\n%s", c.logs.String())
	}
}

func (n *node) stop() {
	n.cancel()
	<-n.done
}

type agentOpts struct {
	class    string
	approve  bool
	slots    int
	interval time.Duration
	tokens   int
	via      string // dial the coordinator through this address
	mutate   func(*agent.Options)
}

// join enrols and starts an agent.
func (c *cluster) join(name string, o agentOpts) *node {
	c.t.Helper()
	if o.class == "" {
		o.class = wire.ClassServer
	}
	ctx := context.Background()
	token, err := coord.CreateInvite(ctx, c.st, name, o.approve, time.Hour, time.Now())
	if err != nil {
		c.t.Fatal(err)
	}
	dir := filepath.Join(c.dir, "agent-"+name)
	addr := c.co.Addr()
	if o.via != "" {
		addr = o.via
	}
	if _, err := agent.Join(ctx, agent.JoinOptions{Coordinator: addr, Token: token, Pin: c.co.Pin(), DataDir: dir, Name: name, Class: o.class}); err != nil {
		c.t.Fatal(err)
	}
	return c.start(name, dir, o)
}

func (c *cluster) start(name, dir string, o agentOpts) *node {
	c.t.Helper()
	n := &node{name: name, done: make(chan struct{}), engines: map[string]*standin.Engine{}, ports: map[string]int{}}
	n.presence.Store(agent.Presence{IdleSeconds: 1e6})
	if o.interval == 0 {
		o.interval = 10 * time.Millisecond
	}
	opts := agent.Options{
		DataDir: dir,
		Launcher: agent.InProcessLauncher{New: func(spec agent.EngineSpec) http.Handler {
			model := spec.Model
			e := standin.New(standin.Options{Alias: model, Tokens: o.tokens, Interval: o.interval, Tag: "-" + name, Context: spec.Context})
			n.mu.Lock()
			n.engines[model] = e
			n.ports[model] = spec.Port
			n.mu.Unlock()
			return e
		}},
		Logger:       slog.New(slog.NewTextHandler(c.logs, &slog.HandlerOptions{Level: slog.LevelDebug})).With("agent", name),
		Presence:     func() agent.Presence { return n.presence.Load().(agent.Presence) },
		MemoryBudget: 1 << 30,
		Slots:        o.slots,
		IdleAfter:    time.Second,
		DrainLimit:   5 * time.Second,
		HealthEvery:  200 * time.Millisecond,
		Heartbeat:    100 * time.Millisecond,
		EnginePorts:  [2]int{enginePortLo, enginePortHi},
	}
	if o.mutate != nil {
		o.mutate(&opts)
	}
	a, err := agent.New(opts)
	if err != nil {
		c.t.Fatal(err)
	}
	n.a = a
	ctx, cancel := context.WithCancel(context.Background())
	n.cancel = cancel
	go func() {
		defer close(n.done)
		err := a.Run(ctx)
		n.mu.Lock()
		n.err = err
		n.mu.Unlock()
	}()
	c.agents[name] = n
	return n
}

// waitFor polls cond until it holds or the timeout passes.
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// view returns the coordinator's view of a machine.
func (c *cluster) view(id string) coord.MachineView {
	for _, v := range c.co.Machines() {
		if v.ID == id {
			return v
		}
	}
	return coord.MachineView{}
}

func (c *cluster) readyCount(model string) int {
	n := 0
	for _, v := range c.co.Machines() {
		if v.Online && v.Idle > 0 && !v.Resting {
			for _, r := range v.Ready {
				if r == model {
					n++
				}
			}
		}
	}
	return n
}

// startGateway runs the real gateway with a pool backend in front of the
// coordinator.
func (c *cluster) startGateway() {
	c.t.Helper()
	cfg, err := config.Parse([]byte(`
backends:
  - {id: pool, kind: pool, where: own, models: [m1, m2]}
routing:
  rules:
    - {name: default, match: {model: songbird}, targets: [{backend: pool, model: m1}]}
`))
	if err != nil {
		c.t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(c.dir, "data")
	cfg.Pool = c.pool
	cfg.Pool.CertTTL = config.Duration(time.Hour) // the coordinator already runs; only validation reads it here
	cfg.Limits.MaxConcurrentPerKey = 200
	cfg.Limits.RequestsPerMinutePerKey = 100000
	cfg.Limits.BackendFailures = 1000 // keep the pool backend itself from resting during tests
	if errs := cfg.Validate(); len(errs) > 0 {
		c.t.Fatal(errs)
	}
	cfg.Pool = c.pool
	c.recs = &syncBuffer{}
	v := keys.NewVerifier(c.st, keys.VerifierOptions{CacheTTL: time.Second})
	full, _, err := keys.Create(context.Background(), c.st, keys.CreateParams{Name: "test"}, time.Now())
	if err != nil {
		c.t.Fatal(err)
	}
	c.gwKey = full
	backends, err := backend.NewSet(backend.Options{Config: cfg, UserAgent: "songbird/test", PoolTransport: c.co})
	if err != nil {
		c.t.Fatal(err)
	}
	srv, err := gateway.New(gateway.Options{Config: cfg, Store: c.st, Verifier: v, Records: record.NewWriter(c.recs),
		Router: routing.New(cfg, nil), Backends: backends})
	if err != nil {
		c.t.Fatal(err)
	}
	ln := listen(c.t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Serve(ctx, ln)
	}()
	c.gwURL = "http://" + ln.Addr().String()
	tr := &http.Transport{MaxIdleConnsPerHost: 64}
	c.client = &http.Client{Transport: tr}
	c.stopGW = func() {
		cancel()
		<-done
		tr.CloseIdleConnections()
		v.Close()
	}
}

// result is one request through the gateway.
type result struct {
	status   int
	body     string
	complete bool // a streamed answer ended with [DONE]
	err      error
	reqID    string
	sentAt   time.Time
}

func (c *cluster) chat(ctx context.Context, stream bool) result {
	body := fmt.Sprintf(`{"model":"songbird","stream":%v,"messages":[{"role":"user","content":"hi"}]}`, stream)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.gwURL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+c.gwKey)
	req.Header.Set("Content-Type", "application/json")
	r := result{sentAt: time.Now()}
	resp, err := c.client.Do(req)
	if err != nil {
		r.err = err
		return r
	}
	defer resp.Body.Close()
	r.status = resp.StatusCode
	r.reqID = resp.Header.Get("x-songbird-request-id")
	data, err := io.ReadAll(resp.Body)
	r.body, r.err = string(data), err
	r.complete = strings.Contains(r.body, "[DONE]") || (!stream && strings.Contains(r.body, `"finish_reason":"stop"`))
	return r
}

// records parses the route record lines by request id.
func (c *cluster) records() map[string]record.Record {
	out := map[string]record.Record{}
	for _, line := range strings.Split(strings.TrimSpace(c.recs.String()), "\n") {
		var r record.Record
		if json.Unmarshal([]byte(line), &r) == nil {
			out[r.RequestID] = r
		}
	}
	return out
}
