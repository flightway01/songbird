// Package agent is `songbird agent`: it runs on each pooled machine, dials
// out to the coordinator over mutual TLS, reports the machine's status,
// loads the models it is asked to hold, and serves them through tunnels the
// coordinator sends requests down. Nothing dials in to the machine.
//
// Courtesy: a laptop serves only while its person is away and it is on
// mains power. When the person returns it takes no new requests, lets
// in-flight ones finish up to a limit, then unloads its models.
package agent

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/flightway01/songbird/internal/pool/pki"
	"github.com/flightway01/songbird/internal/pool/wire"
)

// Options configure a running agent.
type Options struct {
	DataDir  string
	Launcher Launcher
	Logger   *slog.Logger
	// Presence reads the person's presence; SystemPresence when nil.
	Presence PresenceFunc
	// Seeds are pre-seeded model directories.
	Seeds       []string
	CacheBudget int64 // bytes; 0 means no limit
	// MemoryBudget is what models may use; default 75% of memory.
	MemoryBudget int64
	Slots        int           // requests at once per model; default 4
	IdleAfter    time.Duration // laptop: person away this long; default 5m
	DrainLimit   time.Duration // laptop: in-flight grace when the person returns; default 60s
	IdleTunnels  int           // default 4
	MaxTunnels   int           // default 32
	LoadTimeout  time.Duration // engine health after start; default 10m
	HealthEvery  time.Duration // default 5s
	// MaxEngineFailures in a row mark a model failed; default 5.
	MaxEngineFailures int
	// Heartbeat until the coordinator says otherwise; default 3s.
	Heartbeat time.Duration
	// UnreachableGrace is how long models stay loaded while the
	// coordinator cannot be reached; default 2m.
	UnreachableGrace time.Duration
	// IdleTunnelTimeout closes a tunnel with no request or keep-alive check
	// for this long; default 30s (the coordinator checks every 5s).
	IdleTunnelTimeout time.Duration
	// EnginePorts is the loopback port range for engines; zero means any.
	EnginePorts [2]int
}

func (o *Options) defaults() {
	if o.Slots <= 0 {
		o.Slots = 4
	}
	if o.IdleAfter <= 0 {
		o.IdleAfter = 5 * time.Minute
	}
	if o.DrainLimit <= 0 {
		o.DrainLimit = 60 * time.Second
	}
	if o.IdleTunnels <= 0 {
		o.IdleTunnels = 4
	}
	if o.MaxTunnels <= 0 {
		o.MaxTunnels = 32
	}
	if o.LoadTimeout <= 0 {
		o.LoadTimeout = 10 * time.Minute
	}
	if o.HealthEvery <= 0 {
		o.HealthEvery = 5 * time.Second
	}
	if o.MaxEngineFailures <= 0 {
		o.MaxEngineFailures = 5
	}
	if o.Heartbeat <= 0 {
		o.Heartbeat = 3 * time.Second
	}
	if o.UnreachableGrace <= 0 {
		o.UnreachableGrace = 2 * time.Minute
	}
	if o.IdleTunnelTimeout <= 0 {
		o.IdleTunnelTimeout = 30 * time.Second
	}
	if o.Presence == nil {
		o.Presence = SystemPresence
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
}

// Agent is one running machine agent.
type Agent struct {
	o        Options
	st       State
	log      *slog.Logger
	launcher Launcher
	cache    *Cache
	hw       Hardware
	ca       *x509.CertPool
	client   *http.Client
	tr       *http.Transport
	// engineTransport carries requests to the local engines only.
	engineTransport *http.Transport

	certMu sync.Mutex
	cert   *tls.Certificate

	mu        sync.Mutex
	approved  bool
	available bool
	draining  bool
	drainFrom time.Time
	engines   map[string]*engine
	inFlight  int
	reqs      map[*int]context.CancelFunc
	interval  time.Duration

	refuseOnce sync.Once
	refused    *RefusedError // set when the coordinator refused the certificate
	stopRun    context.CancelFunc

	ln       *tunnelListener
	srv      *http.Server
	tmu      sync.Mutex
	tunnels  map[net.Conn]http.ConnState
	dialing  int
	tunWake  chan struct{}
	hbWake   chan struct{}
	runCtx   context.Context
	wg       sync.WaitGroup
	lastFail time.Time
}

// New loads a joined machine's identity from o.DataDir.
func New(o Options) (*Agent, error) {
	o.defaults()
	st, err := LoadState(o.DataDir)
	if err != nil {
		return nil, err
	}
	caPEM, err := os.ReadFile(filepath.Join(o.DataDir, CAFile))
	if err != nil {
		return nil, err
	}
	caCert, err := pki.ParseCert(caPEM)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	cert, err := tls.LoadX509KeyPair(filepath.Join(o.DataDir, CertFile), filepath.Join(o.DataDir, KeyFile))
	if err != nil {
		return nil, err
	}
	cert.Leaf, _ = x509.ParseCertificate(cert.Certificate[0])
	a := &Agent{o: o, st: st, log: o.Logger.With("machine", st.MachineID), launcher: o.Launcher, ca: pool, cert: &cert,
		engines: map[string]*engine{}, reqs: map[*int]context.CancelFunc{}, interval: o.Heartbeat,
		tunnels: map[net.Conn]http.ConnState{}, tunWake: make(chan struct{}, 1), hbWake: make(chan struct{}, 1)}
	if a.launcher == nil {
		return nil, errors.New("agent: an engine launcher is required")
	}
	if r, ok := a.launcher.(interface{ Reap() int }); ok {
		if n := r.Reap(); n > 0 {
			a.log.Warn("agent: stopped engines left running by an earlier agent", "count", n)
		}
	}
	a.hw = DetectHardware()
	if o.MemoryBudget <= 0 {
		a.o.MemoryBudget = a.hw.MemoryBytes * 3 / 4
	}
	a.tr = &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		TLSClientConfig:     a.tlsConfig(),
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     30 * time.Second,
	}
	a.client = &http.Client{Transport: a.tr, Timeout: 30 * time.Second}
	a.engineTransport = &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     60 * time.Second,
		DisableCompression:  true,
	}
	a.cache = &Cache{Dir: filepath.Join(o.DataDir, "models"), Budget: o.CacheBudget, Seeds: o.Seeds, Log: a.log, Fetch: a.fetchModel}
	return a, nil
}

// MachineID is the id the coordinator issued.
func (a *Agent) MachineID() string { return a.st.MachineID }

func (a *Agent) tlsConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		RootCAs:    a.ca,
		ServerName: wire.ServerName,
		NextProtos: []string{"http/1.1"},
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			a.certMu.Lock()
			defer a.certMu.Unlock()
			return a.cert, nil
		},
	}
}

func (a *Agent) url(path string) string { return "https://" + a.st.Coordinator + path }

// Run serves until ctx ends, then closes every connection and stops every
// engine.
func (a *Agent) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.runCtx = ctx
	a.stopRun = cancel
	a.ln = newTunnelListener()
	// A tunnel the coordinator stops checking (it is gone without a word)
	// is closed after IdleTunnelTimeout and replaced.
	a.srv = &http.Server{Handler: a.proxyHandler(), ConnState: a.tunnelState, IdleTimeout: a.o.IdleTunnelTimeout, ErrorLog: slog.NewLogLogger(a.log.Handler(), slog.LevelDebug)}
	a.wg.Add(3)
	go func() { defer a.wg.Done(); a.srv.Serve(a.ln) }()
	go func() { defer a.wg.Done(); a.tunnelLoop(ctx) }()
	go func() { defer a.wg.Done(); a.heartbeatLoop(ctx) }()
	a.log.Info("agent running", "coordinator", a.st.Coordinator, "class", a.st.Class)
	<-ctx.Done()

	a.srv.Close()
	a.ln.Close()
	a.tmu.Lock()
	for c := range a.tunnels {
		c.Close()
	}
	a.tmu.Unlock()
	a.mu.Lock()
	engines := a.engines
	a.engines = map[string]*engine{}
	a.mu.Unlock()
	for _, e := range engines {
		e.cancel()
	}
	a.wg.Wait() // engines too: every supervisor runs under a.wg
	a.tr.CloseIdleConnections()
	a.engineTransport.CloseIdleConnections()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refused != nil {
		return a.refused
	}
	return nil
}

func (a *Agent) kickHeartbeat() {
	select {
	case a.hbWake <- struct{}{}:
	default:
	}
}

// heartbeatLoop checks courtesy, renews the certificate at half-life and
// exchanges status for desired state.
func (a *Agent) heartbeatLoop(ctx context.Context) {
	failures := 0
	lastContact := time.Now()
	for {
		a.courtesy()
		if err := a.maybeRenew(ctx); err != nil && ctx.Err() == nil {
			if r, ok := a.refusal(err); ok {
				a.refuse(r)
				return
			}
			a.log.Warn("agent: certificate renewal failed", "error", err)
		}
		d, err := a.beat(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if r, ok := a.refusal(err); ok {
				a.refuse(r)
				return
			}
			failures++
			if failures == 1 || failures%10 == 0 {
				a.log.Warn("agent: heartbeat failed", "error", err, "failures", failures)
			}
			a.unreachable(lastContact, err)
		} else {
			failures, lastContact = 0, time.Now()
			a.apply(ctx, d)
		}
		a.mu.Lock()
		wait := a.interval
		a.mu.Unlock()
		if failures > 0 {
			wait = min(wait*time.Duration(failures), 30*time.Second)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		case <-a.hbWake:
		}
	}
}

// courtesy applies the person-first rules. A server always serves. A
// laptop serves only when its person has been away for IdleAfter and it
// is on mains; when that stops it drains, then unloads.
func (a *Agent) courtesy() {
	ok, reason := true, ""
	if a.st.Class == wire.ClassLaptop {
		p := a.o.Presence()
		switch {
		case p.OnBattery:
			ok, reason = false, "on battery"
		case p.IdleSeconds < 0:
			ok, reason = false, "idle time unknown"
		case p.IdleSeconds < a.o.IdleAfter.Seconds():
			ok, reason = false, "person is using the machine"
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.available && !ok:
		a.available, a.draining, a.drainFrom = false, true, time.Now()
		a.log.Info("agent: person-first; draining", "why", reason, "in_flight", a.inFlight)
		go a.kickHeartbeat()
	case !a.available && ok && !a.draining:
		a.available = true
		a.log.Info("agent: available for pooled requests")
	}
	if a.draining && (a.inFlight == 0 || time.Since(a.drainFrom) > a.o.DrainLimit) {
		if a.inFlight > 0 {
			a.log.Warn("agent: drain limit reached; cancelling in-flight requests", "in_flight", a.inFlight)
			for _, cancel := range a.reqs {
				cancel()
			}
		}
		for name, e := range a.engines {
			e.cancel()
			delete(a.engines, name)
		}
		a.draining = false
		a.log.Info("agent: drained; models unloaded")
	}
}

// status builds the heartbeat body.
func (a *Agent) status() wire.Status {
	p := Presence{IdleSeconds: -1}
	if a.st.Class == wire.ClassLaptop {
		p = a.o.Presence()
	}
	s := wire.Status{Name: a.st.Name, Class: a.st.Class, OS: a.hw.OS, Arch: a.hw.Arch, CPU: a.hw.CPU, Cores: a.hw.Cores,
		Accelerator: a.hw.Accelerator, MemoryBytes: a.hw.MemoryBytes, FreeBytes: FreeMemory(), BudgetBytes: a.o.MemoryBudget,
		IdleSeconds: p.IdleSeconds, OnBattery: p.OnBattery, Slots: a.o.Slots}
	s.Hostname, _ = os.Hostname()
	a.mu.Lock()
	defer a.mu.Unlock()
	s.Available, s.Draining, s.InFlight = a.available, a.draining, a.inFlight
	if !a.available {
		s.Reason = "not available"
		if a.draining {
			s.Reason = "draining"
		}
	}
	for _, e := range a.engines {
		s.Models = append(s.Models, e.status())
	}
	return s
}

func (a *Agent) beat(ctx context.Context) (wire.Desired, error) {
	body, _ := json.Marshal(a.status())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url(wire.PathHeartbeat), bytes.NewReader(body))
	if err != nil {
		return wire.Desired{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return wire.Desired{}, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return wire.Desired{}, statusError{resp.StatusCode}
	}
	var d wire.Desired
	if err := json.Unmarshal(data, &d); err != nil {
		return wire.Desired{}, err
	}
	return d, nil
}

// apply moves loaded models toward the desired state.
func (a *Agent) apply(ctx context.Context, d wire.Desired) {
	a.mu.Lock()
	defer a.mu.Unlock()
	wasApproved := a.approved
	a.approved = d.Status == "approved"
	if d.HeartbeatMS > 0 {
		a.interval = time.Duration(d.HeartbeatMS) * time.Millisecond
	}
	if a.approved && !wasApproved {
		a.log.Info("agent: approved by the coordinator")
		select {
		case a.tunWake <- struct{}{}:
		default:
		}
	}
	if !a.available || a.draining {
		return
	}
	want := map[string]wire.DesiredModel{}
	for _, m := range d.Models {
		if wire.ValidModelName(m.Name) && wire.ValidSHA256(m.SHA256) {
			want[m.Name] = m
		}
	}
	for name, m := range want {
		if m.Context <= 0 || m.Context > wire.MaxContext {
			m.Context = 0 // the engine's own default
		}
		want[name] = m
	}
	for name, e := range a.engines {
		if w, ok := want[name]; !ok || w.SHA256 != e.sha || w.Context != e.context {
			a.log.Info("agent: unloading model", "model", name)
			e.cancel()
			delete(a.engines, name)
		}
	}
	for name, m := range want {
		if _, ok := a.engines[name]; ok {
			continue
		}
		ectx, cancel := context.WithCancel(ctx)
		e := &engine{name: name, sha: m.SHA256, size: m.Size, context: m.Context, cancel: cancel, done: make(chan struct{}), state: wire.StateFetching}
		a.engines[name] = e
		a.log.Info("agent: loading model", "model", name, "context_per_request", m.Context, "slots", a.o.Slots)
		a.wg.Add(1)
		go func() { defer a.wg.Done(); e.supervise(ectx, a) }()
	}
}

// maybeRenew asks for a new certificate once half the current one's life
// has passed. A fresh key is made each time; it never leaves the machine.
func (a *Agent) maybeRenew(ctx context.Context) error {
	a.certMu.Lock()
	leaf := a.cert.Leaf
	a.certMu.Unlock()
	half := leaf.NotBefore.Add(leaf.NotAfter.Sub(leaf.NotBefore) / 2)
	if time.Now().Before(half) {
		return nil
	}
	key, err := pki.NewKey()
	if err != nil {
		return err
	}
	csr, err := pki.CSR(key)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(wire.RenewRequest{CSR: string(csr)})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url(wire.PathRenew), bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return statusError{resp.StatusCode}
	}
	var rr wire.RenewResponse
	if err := json.Unmarshal(data, &rr); err != nil {
		return err
	}
	return a.installCert([]byte(rr.Cert), key)
}

func (a *Agent) installCert(certPEM []byte, key *ecdsa.PrivateKey) error {
	keyPEM := pki.EncodeKey(key)
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return err
	}
	cert.Leaf, _ = x509.ParseCertificate(cert.Certificate[0])
	if err := writePrivate(filepath.Join(a.o.DataDir, KeyFile), keyPEM); err != nil {
		return err
	}
	if err := writePrivate(filepath.Join(a.o.DataDir, CertFile), certPEM); err != nil {
		return err
	}
	a.certMu.Lock()
	a.cert = &cert
	a.certMu.Unlock()
	a.tr.CloseIdleConnections()
	a.log.Info("agent: certificate renewed", "expires", cert.Leaf.NotAfter.Format(time.RFC3339))
	return nil
}

// CertExpiry is when the current certificate expires.
func (a *Agent) CertExpiry() time.Time {
	a.certMu.Lock()
	defer a.certMu.Unlock()
	return a.cert.Leaf.NotAfter
}

// fetchModel asks the coordinator for a model file from offset on.
func (a *Agent) fetchModel(ctx context.Context, sha string, offset int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url(wire.PathModels+sha), nil)
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	// No overall timeout: model files are large. The context bounds it.
	c := &http.Client{Transport: a.tr}
	return c.Do(req)
}
