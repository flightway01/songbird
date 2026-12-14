// Package coord is the pool coordinator. It runs inside `songbird serve`
// when the pool is enabled.
//
// Machines dial out to its own listener over mutual TLS (certificates from
// the pool's private authority, package pki). They enrol with a one-time
// invite, send a heartbeat with their status and get back the models they
// should hold, and keep a few "tunnel" connections open: HTTP requests the
// coordinator upgrades and hijacks, after which the machine serves HTTP on
// them. To use a machine the coordinator takes one of its idle tunnels and
// writes an ordinary request down it. Nothing ever dials in to a machine.
//
// The coordinator is the gateway's transport for the `pool` backend kind:
// Coordinator implements http.RoundTripper, choosing a ready machine with
// the fewest requests in flight, resting machines that fail, and retrying
// once on another machine when the first fails before answering.
package coord

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/flightway01/songbird/internal/audit"
	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/pool/pki"
	"github.com/flightway01/songbird/internal/pool/wire"
	"github.com/flightway01/songbird/internal/store"
)

// Dir is the pool's directory inside the gateway's data directory.
const Dir = "pool"

// CADir returns where the authority lives for a data directory.
func CADir(dataDir string) string { return filepath.Join(dataDir, Dir) }

// maxTunnels caps the tunnels one machine may hold open.
const maxTunnels = 64

// Options configures a Coordinator.
type Options struct {
	Config  config.Pool
	Store   store.PoolStore
	DataDir string // the gateway's data_dir; the authority goes in DataDir/pool
	Logger  *slog.Logger
	Now     func() time.Time
	// Audit, when set, records each machine that joins; a join that cannot
	// be audited is refused.
	Audit *audit.Log
	// Listener, when set, is used instead of listening on Config.Listen.
	Listener net.Listener
}

// Coordinator is the running pool.
type Coordinator struct {
	cfg   config.Pool
	st    store.PoolStore
	ca    *pki.CA
	log   *slog.Logger
	now   func() time.Time
	audit *audit.Log

	srv *http.Server
	ln  net.Listener

	certMu sync.Mutex
	cert   *tls.Certificate
	hosts  []string

	mu       sync.Mutex
	machines map[string]*machine
	models   map[string]store.Model // by name
	shapes   map[string]modelShape  // by file hash; zero when the header could not be read
	conns    map[net.Conn]string    // open non-tunnel connections by machine
	wake     chan struct{}          // closed and replaced on any change
	waiting  map[string]map[*int]time.Time
	longWait map[string]time.Time // last time a request for a model waited past scale_up_wait
	lastBusy map[string]time.Time // start of each model's current quiet period
	shortLog map[string]time.Time // last "below min_replicas" warning per model and reason
	closed   bool

	retries atomic.Int64
	pinging atomic.Bool

	stop context.CancelFunc
	wg   sync.WaitGroup
}

// machine is the coordinator's view of one enrolled machine.
type machine struct {
	id       string
	rec      store.Machine
	status   wire.Status
	lastSeen time.Time
	lastPut  time.Time // last time last_seen was written to storage
	online   bool

	desired   map[string]bool      // model names placed here
	failed    map[string]time.Time // model -> not before, after a load failure
	inFlight  int
	lastPick  time.Time // ties on in-flight go to the least recently picked
	restUntil time.Time
	idle      []*tunnel
	tunnels   map[*tunnel]bool
}

// Start creates the authority if needed, loads the registry and listens.
func Start(ctx context.Context, o Options) (*Coordinator, error) {
	if o.Store == nil {
		return nil, errors.New("pool: store required")
	}
	ca, err := pki.LoadOrCreateCA(CADir(o.DataDir))
	if err != nil {
		return nil, fmt.Errorf("pool authority: %w", err)
	}
	c := &Coordinator{
		cfg: o.Config, st: o.Store, ca: ca, log: o.Logger, now: o.Now, audit: o.Audit,
		machines: map[string]*machine{}, models: map[string]store.Model{}, conns: map[net.Conn]string{},
		wake: make(chan struct{}), waiting: map[string]map[*int]time.Time{}, shapes: map[string]modelShape{}, longWait: map[string]time.Time{}, lastBusy: map[string]time.Time{}, shortLog: map[string]time.Time{},
	}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	if c.now == nil {
		c.now = time.Now
	}
	if err := c.sync(ctx); err != nil {
		return nil, err
	}
	ln := o.Listener
	if ln == nil {
		ln, err = net.Listen("tcp", o.Config.Listen)
		if err != nil {
			return nil, fmt.Errorf("pool listen: %w", err)
		}
	}
	c.ln = ln
	for _, a := range []string{o.Config.Listen, o.Config.Advertise, ln.Addr().String()} {
		if h, _, err := net.SplitHostPort(a); err == nil && h != "" {
			c.hosts = append(c.hosts, h)
		}
	}
	c.hosts = append(c.hosts, "localhost", "127.0.0.1")
	c.srv = &http.Server{
		Handler:           c.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ConnState:         c.connState,
		ErrorLog:          slog.NewLogLogger(c.log.Handler(), slog.LevelDebug),
		TLSConfig: &tls.Config{
			MinVersion:       tls.VersionTLS13,
			GetCertificate:   c.serverCert,
			ClientAuth:       tls.VerifyClientCertIfGiven,
			ClientCAs:        ca.Pool(),
			NextProtos:       []string{"http/1.1"},
			VerifyConnection: c.verifyConnection,
		},
	}
	runCtx, cancel := context.WithCancel(context.Background())
	c.stop = cancel
	c.wg.Add(2)
	go func() {
		defer c.wg.Done()
		if err := c.srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			c.log.Error("pool listener stopped", "error", err)
		}
	}()
	go func() {
		defer c.wg.Done()
		c.loop(runCtx)
	}()
	c.log.Info("pool coordinator listening", "addr", ln.Addr().String(), "pin", ca.Pin())
	return c, nil
}

// Addr is the listener's address.
func (c *Coordinator) Addr() string { return c.ln.Addr().String() }

// Pin is the authority's pin, as printed in join commands.
func (c *Coordinator) Pin() string { return c.ca.Pin() }

// Close stops the listener, closes every machine connection and waits for
// the coordinator's goroutines.
func (c *Coordinator) Close() error {
	c.mu.Lock()
	c.closed = true
	for _, m := range c.machines {
		c.closeMachineLocked(m)
	}
	c.broadcastLocked()
	c.mu.Unlock()
	c.stop()
	err := c.srv.Close()
	c.wg.Wait()
	return err
}

// serverCert returns the listener's certificate, reissuing it a week before
// it expires.
func (c *Coordinator) serverCert(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.certMu.Lock()
	defer c.certMu.Unlock()
	if c.cert == nil || time.Until(c.cert.Leaf.NotAfter) < 7*24*time.Hour {
		cert, err := c.ca.IssueServer(wire.ServerName, c.hosts, 90*24*time.Hour)
		if err != nil {
			return nil, err
		}
		c.cert = &cert
	}
	return c.cert, nil
}

// verifyConnection checks every handshake that presents a client
// certificate against the registry: the machine must exist and not be
// revoked. Expiry and signature were already checked by TLS.
func (c *Coordinator) verifyConnection(cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return nil
	}
	id := cs.PeerCertificates[0].Subject.CommonName
	if !wire.ValidMachineID(id) {
		return errors.New("certificate does not name a machine")
	}
	c.mu.Lock()
	m, ok := c.machines[id]
	revoked := ok && m.rec.Status == store.MachineRevoked
	c.mu.Unlock()
	if !ok {
		// Not in memory yet (enrolled a moment ago by another process):
		// ask storage.
		rec, err := c.st.GetMachine(context.Background(), id)
		if err != nil {
			return errors.New("unknown machine")
		}
		revoked = rec.Status == store.MachineRevoked
	}
	if revoked {
		return errors.New("machine is revoked")
	}
	return nil
}

// connState tracks open connections per machine so revocation can close
// them at once. Tunnels are tracked separately once hijacked.
func (c *Coordinator) connState(conn net.Conn, st http.ConnState) {
	switch st {
	case http.StateActive:
		tc, ok := conn.(*tls.Conn)
		if !ok {
			return
		}
		cs := tc.ConnectionState()
		if len(cs.PeerCertificates) == 0 {
			return
		}
		id := cs.PeerCertificates[0].Subject.CommonName
		c.mu.Lock()
		if m, ok := c.machines[id]; ok && m.rec.Status == store.MachineRevoked {
			conn.Close()
		} else {
			c.conns[conn] = id
		}
		c.mu.Unlock()
	case http.StateClosed, http.StateHijacked:
		c.mu.Lock()
		delete(c.conns, conn)
		c.mu.Unlock()
	}
}

// loop syncs with storage, notices silent machines and places models.
func (c *Coordinator) loop(ctx context.Context) {
	tick := min(max(c.cfg.HeartbeatInterval.D()/3, 50*time.Millisecond), time.Second)
	t := time.NewTicker(tick)
	defer t.Stop()
	lastSync := c.now()
	lastPing := c.now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if c.now().Sub(lastSync) >= time.Second {
			if err := c.sync(ctx); err != nil && ctx.Err() == nil {
				c.log.Warn("pool: reading registry failed", "error", err)
			}
			lastSync = c.now()
		}
		c.mu.Lock()
		c.expireLocked()
		c.placeLocked()
		c.mu.Unlock()
		if c.now().Sub(lastPing) >= c.cfg.TunnelKeepAlive.D() && c.pinging.CompareAndSwap(false, true) {
			lastPing = c.now()
			c.wg.Add(1)
			go func() {
				defer c.wg.Done()
				defer c.pinging.Store(false)
				c.keepAlive()
			}()
		}
	}
}

// Sync reads machines and models from storage now. Changes made by the
// command line (approve, revoke, models add) are otherwise picked up within
// a second.
func (c *Coordinator) Sync(ctx context.Context) error { return c.sync(ctx) }

func (c *Coordinator) sync(ctx context.Context) error {
	recs, err := c.st.ListMachines(ctx)
	if err != nil {
		return err
	}
	models, err := c.st.ListModels(ctx)
	if err != nil {
		return err
	}
	// Read the header of each model file not seen before (outside the lock:
	// it is file input).
	c.mu.Lock()
	var unseen []store.Model
	for _, md := range models {
		if _, ok := c.shapes[md.SHA256]; !ok && wire.ValidSHA256(md.SHA256) {
			unseen = append(unseen, md)
		}
	}
	c.mu.Unlock()
	fresh := map[string]modelShape{}
	for _, md := range unseen {
		sh, err := readShape(md.Path)
		if err != nil {
			c.log.Warn("pool: cannot read the model's shape; placement counts its file size only, not its context memory",
				"model", md.Name, "error", err)
		} else {
			c.log.Info("pool: model shape", "model", md.Name, "kv_bytes_per_token", sh.KVBytesPerToken, "trained_context", sh.TrainedContext)
		}
		fresh[md.SHA256] = sh
	}
	c.mu.Lock()
	for k, v := range fresh {
		c.shapes[k] = v
	}
	defer c.mu.Unlock()
	for _, r := range recs {
		m := c.machines[r.ID]
		if m == nil {
			m = newMachine(r)
			c.machines[r.ID] = m
		}
		was := m.rec.Status
		m.rec = r
		if r.Status == store.MachineRevoked && was != store.MachineRevoked {
			c.log.Info("pool: machine revoked; closing its connections", "machine", r.ID)
			c.closeMachineLocked(m)
		}
	}
	c.models = map[string]store.Model{}
	for _, md := range models {
		if wire.ValidModelName(md.Name) && wire.ValidSHA256(md.SHA256) {
			c.models[md.Name] = md
		}
	}
	c.broadcastLocked()
	return nil
}

func newMachine(r store.Machine) *machine {
	return &machine{id: r.ID, rec: r, desired: map[string]bool{}, failed: map[string]time.Time{}, tunnels: map[*tunnel]bool{}}
}

// closeMachineLocked closes every connection of a machine and forgets
// where its models were.
func (c *Coordinator) closeMachineLocked(m *machine) {
	for t := range m.tunnels {
		t.conn.Close()
	}
	m.tunnels = map[*tunnel]bool{}
	m.idle = nil
	for conn, id := range c.conns {
		if id == m.id {
			conn.Close()
			delete(c.conns, conn)
		}
	}
	m.online = false
	m.desired = map[string]bool{}
}

// expireLocked marks machines whose heartbeat stopped as offline.
func (c *Coordinator) expireLocked() {
	now := c.now()
	for _, m := range c.machines {
		if m.online && now.Sub(m.lastSeen) > c.cfg.MachineTimeout.D() {
			c.log.Warn("pool: machine stopped sending heartbeats; moving its models", "machine", m.id)
			c.closeMachineLocked(m)
			c.broadcastLocked()
		}
	}
}

func (c *Coordinator) broadcastLocked() {
	close(c.wake)
	c.wake = make(chan struct{})
}

func newMachineID() string {
	var b [6]byte
	rand.Read(b[:])
	return "m-" + hex.EncodeToString(b[:])
}

// MachineView is a snapshot of one machine, for tests and status output.
type MachineView struct {
	ID        string
	Status    string
	Online    bool
	Available bool
	Resting   bool
	InFlight  int
	Idle      int
	Desired   []string
	Ready     []string
	// Context is the tokens of context per request each ready model is
	// served with, as the machine reports it.
	Context map[string]int
}

// Machines returns a snapshot of every machine.
func (c *Coordinator) Machines() []MachineView {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	var out []MachineView
	for _, m := range c.machines {
		v := MachineView{ID: m.id, Status: m.rec.Status, Online: m.online, Available: m.status.Available && !m.status.Draining,
			Resting: now.Before(m.restUntil), InFlight: m.inFlight, Idle: len(m.idle)}
		for name := range m.desired {
			v.Desired = append(v.Desired, name)
		}
		for _, ms := range m.status.Models {
			if ms.State == wire.StateReady {
				v.Ready = append(v.Ready, ms.Name)
				if v.Context == nil {
					v.Context = map[string]int{}
				}
				v.Context[ms.Name] = ms.Context
			}
		}
		out = append(out, v)
	}
	return out
}
