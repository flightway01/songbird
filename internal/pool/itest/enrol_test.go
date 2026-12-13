package itest

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/pool/agent"
	"github.com/flightway01/songbird/internal/pool/coord"
	"github.com/flightway01/songbird/internal/pool/pki"
	"github.com/flightway01/songbird/internal/pool/wire"
	"github.com/flightway01/songbird/internal/store"
)

func (c *cluster) tryJoin(token, pin, name string) error {
	_, err := agent.Join(context.Background(), agent.JoinOptions{Coordinator: c.co.Addr(), Token: token, Pin: pin,
		DataDir: filepath.Join(c.dir, "agent-"+name), Name: name, Class: wire.ClassServer})
	return err
}

func TestEnrolment(t *testing.T) {
	c := newCluster(t, nil)
	ctx := context.Background()
	now := time.Now()

	// Happy path, and the files it leaves are private.
	good, _ := coord.CreateInvite(ctx, c.st, "", false, time.Hour, now)
	if err := c.tryJoin(good, c.co.Pin(), "ok"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{agent.KeyFile, agent.CertFile, agent.StateFile, agent.CAFile} {
		fi, err := os.Stat(filepath.Join(c.dir, "agent-ok", f))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", f, fi.Mode(), err)
		}
	}
	st, _ := agent.LoadState(filepath.Join(c.dir, "agent-ok"))
	if !wire.ValidMachineID(st.MachineID) {
		t.Errorf("machine id %q", st.MachineID)
	}

	// The same token again.
	if err := c.tryJoin(good, c.co.Pin(), "reuse"); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Errorf("reused token: %v", err)
	}
	// Wrong pin: the agent refuses before sending the token, so the token
	// is still good afterwards.
	other, _ := pki.LoadOrCreateCA(filepath.Join(t.TempDir(), "other"))
	fresh, _ := coord.CreateInvite(ctx, c.st, "", false, time.Hour, now)
	if err := c.tryJoin(fresh, other.Pin(), "pin"); err == nil || !strings.Contains(err.Error(), "pin") {
		t.Errorf("wrong pin: %v", err)
	}
	if err := c.tryJoin(fresh, c.co.Pin(), "pin2"); err != nil {
		t.Errorf("token after a wrong-pin attempt: %v", err)
	}
	// Expired and unknown tokens.
	old, _ := coord.CreateInvite(ctx, c.st, "", false, time.Millisecond, now.Add(-time.Second))
	if err := c.tryJoin(old, c.co.Pin(), "old"); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Errorf("expired token: %v", err)
	}
	if err := c.tryJoin("sbj_nonsense", c.co.Pin(), "unknown"); err == nil || !strings.Contains(err.Error(), "not known") {
		t.Errorf("unknown token: %v", err)
	}
}

func TestPendingUntilApproved(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) { p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 1, MaxReplicas: 1}} })
	n := c.join("p", agentOpts{approve: false})
	id := n.a.MachineID()
	waitFor(t, 5*time.Second, "pending machine online", func() bool { return c.view(id).Online })
	time.Sleep(500 * time.Millisecond)
	if v := c.view(id); v.Status != store.MachinePending || v.Idle != 0 || len(v.Desired) != 0 {
		t.Fatalf("pending machine got work: %+v", v)
	}
	if err := c.st.SetMachineStatus(context.Background(), id, store.MachineApproved, time.Now()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "approved machine serving", func() bool { return c.readyCount("m1") == 1 })
}

func TestRenewalKeepsTheMachineConnected(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) {
		p.CertTTL = config.Duration(2 * time.Second)
		p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 1, MaxReplicas: 1}}
	})
	n := c.join("r", agentOpts{approve: true})
	first := n.a.CertExpiry()
	waitFor(t, 5*time.Second, "renewal", func() bool { return n.a.CertExpiry().After(first) })
	// Past the first certificate's expiry the machine still works.
	time.Sleep(time.Until(first) + 300*time.Millisecond)
	waitFor(t, 3*time.Second, "machine online after first cert expired", func() bool {
		v := c.view(n.a.MachineID())
		return v.Online && c.readyCount("m1") == 1
	})
	c.startGateway()
	if r := c.chat(context.Background(), true); r.status != 200 || !r.complete {
		t.Fatalf("after renewal: %d %q", r.status, r.body)
	}
	m, _ := c.st.GetMachine(context.Background(), n.a.MachineID())
	if !m.CertExpires.After(first) {
		t.Errorf("stored expiry not updated: %v", m.CertExpires)
	}
}

// clientTLS builds a client config with the given certificate.
func (c *cluster) clientTLS(t *testing.T, cert tls.Certificate) *tls.Config {
	ca, err := pki.LoadOrCreateCA(coord.CADir(filepath.Join(c.dir, "data")))
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{RootCAs: ca.Pool(), ServerName: wire.ServerName, Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}}
}

func (c *cluster) heartbeatWith(cfg *tls.Config) error {
	tr := &http.Transport{TLSClientConfig: cfg}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr, Timeout: 3 * time.Second}).Post("https://"+c.co.Addr()+wire.PathHeartbeat, "application/json", strings.NewReader(`{}`))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != 200 {
		return &statusErr{resp.StatusCode}
	}
	return nil
}

type statusErr struct{ code int }

func (e *statusErr) Error() string { return http.StatusText(e.code) }

func TestExpiredCertificateIsRefused(t *testing.T) {
	c := newCluster(t, nil)
	n := c.join("x", agentOpts{approve: true})
	id := n.a.MachineID()
	ca, _ := pki.LoadOrCreateCA(coord.CADir(filepath.Join(c.dir, "data")))
	key, _ := pki.NewKey()
	certPEM, _, err := ca.IssueClientWindow(&key.PublicKey, id, time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	expired, _ := tls.X509KeyPair(certPEM, pki.EncodeKey(key))
	if err := c.heartbeatWith(c.clientTLS(t, expired)); err == nil {
		t.Fatal("expired certificate accepted")
	}
	// The same machine with a valid certificate is accepted, so it was the
	// expiry that was refused.
	validPEM, _, _ := ca.IssueClientWindow(&key.PublicKey, id, time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	valid, _ := tls.X509KeyPair(validPEM, pki.EncodeKey(key))
	if err := c.heartbeatWith(c.clientTLS(t, valid)); err != nil {
		t.Fatalf("valid certificate refused: %v", err)
	}
	// A certificate from another authority, naming the same machine.
	other, _ := pki.LoadOrCreateCA(filepath.Join(t.TempDir(), "other"))
	forgedPEM, _, _ := other.IssueClientWindow(&key.PublicKey, id, time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	forged, _ := tls.X509KeyPair(forgedPEM, pki.EncodeKey(key))
	if err := c.heartbeatWith(c.clientTLS(t, forged)); err == nil {
		t.Fatal("certificate from another authority accepted")
	}
}

func TestRevocationClosesLiveConnections(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) { p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 1, MaxReplicas: 1}} })
	n := c.join("v", agentOpts{approve: true, tokens: 200, interval: 20 * time.Millisecond})
	id := n.a.MachineID()
	c.startGateway()
	waitFor(t, 10*time.Second, "ready", func() bool { return c.readyCount("m1") == 1 })

	// A long stream is running when the machine is revoked.
	got := make(chan result, 1)
	go func() { got <- c.chat(context.Background(), true) }()
	waitFor(t, 5*time.Second, "stream on the machine", func() bool { e := n.engine("m1"); return e != nil && e.InFlight() == 1 })
	revokedAt := time.Now()
	if err := c.st.SetMachineStatus(context.Background(), id, store.MachineRevoked, time.Now()); err != nil {
		t.Fatal(err)
	}
	c.co.Sync(context.Background())
	r := <-got
	if r.complete || time.Since(revokedAt) > time.Second {
		t.Fatalf("stream was not cut at revocation (complete=%v after %s)", r.complete, time.Since(revokedAt))
	}
	if v := c.view(id); v.Online || v.Idle != 0 {
		t.Errorf("revoked machine still connected: %+v", v)
	}
	// It cannot come back: its certificate is refused at the handshake.
	cert, err := tls.LoadX509KeyPair(filepath.Join(c.dir, "agent-v", agent.CertFile), filepath.Join(c.dir, "agent-v", agent.KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.heartbeatWith(c.clientTLS(t, cert)); err == nil {
		t.Fatal("revoked machine's certificate still accepted")
	}
	time.Sleep(300 * time.Millisecond)
	if v := c.view(id); v.Online {
		t.Error("revoked machine came back online")
	}
	if r := c.chat(context.Background(), true); r.status == 200 {
		t.Error("request served with the only machine revoked")
	}
}

// Tunnels: a streamed answer arrives chunk by chunk, not all at the end.
func TestTunnelStreamsChunkByChunk(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) { p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 1, MaxReplicas: 1}} })
	c.join("s", agentOpts{approve: true, tokens: 10, interval: 100 * time.Millisecond})
	waitFor(t, 10*time.Second, "ready", func() bool { return c.readyCount("m1") == 1 })
	req, _ := http.NewRequest(http.MethodPost, "http://pool/v1/chat/completions",
		strings.NewReader(`{"model":"m1","stream":true,"messages":[]}`))
	start := time.Now()
	resp, err := c.co.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	var arrivals []time.Duration
	for {
		line, err := br.ReadString('\n')
		if strings.HasPrefix(line, "data: ") {
			arrivals = append(arrivals, time.Since(start))
		}
		if err != nil {
			break
		}
	}
	if len(arrivals) < 10 {
		t.Fatalf("got %d events", len(arrivals))
	}
	if arrivals[0] > 400*time.Millisecond || arrivals[len(arrivals)-1]-arrivals[0] < 700*time.Millisecond {
		t.Fatalf("events did not arrive as they were made: %v", arrivals)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" || len(resp.Header) != 1 {
		t.Errorf("headers from the machine not reduced to a clean content type: %v", resp.Header)
	}
}

// Tunnels: only the model endpoints are reachable, on both sides.
func TestOnlyAllowedPathsAreReachable(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) { p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 1, MaxReplicas: 1}} })
	c.join("s", agentOpts{approve: true})
	waitFor(t, 10*time.Second, "ready", func() bool { return c.readyCount("m1") == 1 })
	for _, p := range []string{"/health", "/v1/models", "/props", "/slots", "/../health"} {
		req, _ := http.NewRequest(http.MethodPost, "http://pool"+p, strings.NewReader(`{"model":"m1"}`))
		if resp, err := c.co.RoundTrip(req); err == nil {
			resp.Body.Close()
			t.Errorf("coordinator relayed %s", p)
		}
	}
	// The agent side refuses paths outside its list even if asked directly
	// through a tunnel (tested in the agent package); here, a model that is
	// not loaded is refused and the coordinator gives up cleanly.
	req, _ := http.NewRequest(http.MethodPost, "http://pool/v1/chat/completions", strings.NewReader(`{"model":"nope"}`))
	if _, err := c.co.RoundTrip(req); err == nil {
		t.Error("unregistered model relayed")
	}
}

// Tunnels: many requests at once share a few machines' tunnels.
func TestManyConcurrentRequests(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) { p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 2, MaxReplicas: 2}} })
	c.join("a", agentOpts{approve: true, slots: 16})
	c.join("b", agentOpts{approve: true, slots: 16})
	c.startGateway()
	waitFor(t, 10*time.Second, "ready", func() bool { return c.readyCount("m1") == 2 })
	rs := c.fire(150, true, 0)
	for _, r := range rs {
		if r.status != 200 || !r.complete {
			t.Fatalf("request failed: %d %q", r.status, r.body)
		}
	}
	for _, v := range c.co.Machines() {
		if v.InFlight != 0 {
			t.Errorf("machine %s still counts %d in flight", v.ID, v.InFlight)
		}
	}
}
