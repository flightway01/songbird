package coord

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/flightway01/songbird/internal/audit"
	"github.com/flightway01/songbird/internal/pool/wire"
	"github.com/flightway01/songbird/internal/store"
)

func (c *Coordinator) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+wire.PathJoin, c.join)
	mux.HandleFunc("POST "+wire.PathRenew, c.renew)
	mux.HandleFunc("POST "+wire.PathHeartbeat, c.heartbeat)
	mux.HandleFunc("GET "+wire.PathTunnel, c.tunnelUpgrade)
	mux.HandleFunc("GET "+wire.PathModels+"{sha}", c.modelFile)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func deny(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func readJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if err := dec.Decode(v); err != nil {
		deny(w, http.StatusBadRequest, "bad request body")
		return false
	}
	return true
}

// peer returns the machine behind a mutually authenticated request.
// approved requires the machine to be approved, not merely pending.
func (c *Coordinator) peer(w http.ResponseWriter, r *http.Request, approved bool) (*machine, bool) {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		deny(w, http.StatusUnauthorized, "a machine certificate is required")
		return nil, false
	}
	id := r.TLS.PeerCertificates[0].Subject.CommonName
	c.mu.Lock()
	m, ok := c.machines[id]
	c.mu.Unlock()
	if !ok {
		// Enrolled by this process after the last sync: load it.
		rec, err := c.st.GetMachine(r.Context(), id)
		if err != nil {
			deny(w, http.StatusForbidden, "unknown machine")
			return nil, false
		}
		c.mu.Lock()
		if m, ok = c.machines[id]; !ok {
			m = newMachine(rec)
			c.machines[id] = m
		}
		c.mu.Unlock()
	}
	c.mu.Lock()
	status := m.rec.Status
	c.mu.Unlock()
	switch {
	case status == store.MachineRevoked:
		deny(w, http.StatusForbidden, "machine is revoked")
		return nil, false
	case approved && status != store.MachineApproved:
		deny(w, http.StatusForbidden, "machine is waiting for approval")
		return nil, false
	}
	return m, true
}

// join enrols a machine with a one-time invite token.
func (c *Coordinator) join(w http.ResponseWriter, r *http.Request) {
	var req wire.JoinRequest
	if !readJSON(w, r, 16<<10, &req) {
		return
	}
	sum := sha256.Sum256([]byte(req.Token))
	id := newMachineID()
	now := c.now()
	inv, err := c.st.UseInvite(r.Context(), sum[:], id, now)
	switch {
	case errors.Is(err, store.ErrNotFound):
		deny(w, http.StatusForbidden, "invite token is not known")
		return
	case errors.Is(err, store.ErrUsed):
		deny(w, http.StatusForbidden, "invite token was already used")
		return
	case errors.Is(err, store.ErrExpired):
		deny(w, http.StatusForbidden, "invite token has expired")
		return
	case err != nil:
		c.log.Error("pool: join failed", "error", err)
		deny(w, http.StatusInternalServerError, "storage error")
		return
	}
	certPEM, cert, err := c.ca.IssueClient([]byte(req.CSR), id, c.cfg.CertTTL.D(), now)
	if err != nil {
		// The token is spent either way: a join is retried with a new invite.
		deny(w, http.StatusBadRequest, "signing request refused")
		return
	}
	name := inv.Name
	if name == "" {
		name = wire.Clean(req.Name, wire.MaxText)
	}
	class := wire.ClassServer
	if req.Class == wire.ClassLaptop {
		class = wire.ClassLaptop
	}
	rec := store.Machine{ID: id, Name: name, Hostname: wire.Clean(req.Hostname, wire.MaxText), Class: class,
		Status: store.MachinePending, Created: now, CertSerial: cert.SerialNumber.Text(16), CertExpires: cert.NotAfter}
	if inv.Approve {
		rec.Status, rec.Approved = store.MachineApproved, now
	}
	create := func() (audit.Target, error) { return audit.Target{}, c.st.CreateMachine(r.Context(), rec) }
	var err2 error
	if c.audit != nil {
		_, err2 = c.audit.Do(audit.System(), audit.MachineJoined, audit.Target{Kind: "machine", ID: id, Name: name, Detail: rec.Status}, create)
	} else {
		_, err2 = create()
	}
	if err2 != nil {
		c.log.Error("pool: join failed", "error", err2)
		if errors.Is(err2, audit.ErrNoAudit) {
			deny(w, http.StatusServiceUnavailable, "the coordinator cannot write its audit log")
			return
		}
		deny(w, http.StatusInternalServerError, "storage error")
		return
	}
	c.mu.Lock()
	c.machines[id] = newMachine(rec)
	c.mu.Unlock()
	c.log.Info("pool: machine joined", "machine", id, "status", rec.Status)
	writeJSON(w, http.StatusOK, wire.JoinResponse{MachineID: id, Status: rec.Status, Cert: string(certPEM), CA: string(c.ca.CertPEM())})
}

// renew issues a fresh certificate to a machine that still holds a valid
// one.
func (c *Coordinator) renew(w http.ResponseWriter, r *http.Request) {
	m, ok := c.peer(w, r, false)
	if !ok {
		return
	}
	var req wire.RenewRequest
	if !readJSON(w, r, 16<<10, &req) {
		return
	}
	certPEM, cert, err := c.ca.IssueClient([]byte(req.CSR), m.id, c.cfg.CertTTL.D(), c.now())
	if err != nil {
		deny(w, http.StatusBadRequest, "signing request refused")
		return
	}
	if err := c.st.SetMachineCert(r.Context(), m.id, cert.SerialNumber.Text(16), cert.NotAfter); err != nil {
		deny(w, http.StatusInternalServerError, "storage error")
		return
	}
	writeJSON(w, http.StatusOK, wire.RenewResponse{Cert: string(certPEM)})
}

// heartbeat takes a machine's status and answers with its desired state.
func (c *Coordinator) heartbeat(w http.ResponseWriter, r *http.Request) {
	m, ok := c.peer(w, r, false)
	if !ok {
		return
	}
	var st wire.Status
	if !readJSON(w, r, 64<<10, &st) {
		return
	}
	st.Sanitize()
	now := c.now()
	c.mu.Lock()
	wasOnline := m.online
	m.status, m.lastSeen, m.online = st, now, true
	// A machine that reports a failed model is not asked for it again for
	// a cooling-off period, so placement moves it elsewhere.
	for _, ms := range st.Models {
		if ms.State == wire.StateFailed && m.desired[ms.Name] {
			delete(m.desired, ms.Name)
			m.failed[ms.Name] = now.Add(c.cfg.Cooldown.D())
			c.log.Warn("pool: model failed on machine", "machine", m.id, "model", ms.Name, "error", ms.Error)
		}
	}
	if !wasOnline {
		c.placeLocked()
	}
	desired := wire.Desired{Status: m.rec.Status, HeartbeatMS: c.cfg.HeartbeatInterval.D().Milliseconds()}
	if m.rec.Status == store.MachineApproved {
		for name := range m.desired {
			md := c.models[name]
			desired.Models = append(desired.Models, wire.DesiredModel{Name: md.Name, SHA256: md.SHA256, Size: md.Size, Context: c.contextFor(md)})
		}
	}
	touch := now.Sub(m.lastPut) > 15*time.Second
	if touch {
		m.lastPut = now
	}
	c.broadcastLocked()
	c.mu.Unlock()
	if !wasOnline {
		c.log.Info("pool: machine online", "machine", m.id, "class", st.Class, "available", st.Available)
	}
	if touch {
		c.st.TouchMachine(r.Context(), m.id, st.Class, st.Hostname, now)
	}
	writeJSON(w, http.StatusOK, desired)
}

// tunnelUpgrade turns the request's connection into a tunnel: after the 101
// answer the machine serves HTTP on it and the coordinator is the client.
func (c *Coordinator) tunnelUpgrade(w http.ResponseWriter, r *http.Request) {
	m, ok := c.peer(w, r, true)
	if !ok {
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), wire.TunnelProtocol) {
		deny(w, http.StatusBadRequest, "upgrade to "+wire.TunnelProtocol+" required")
		return
	}
	c.mu.Lock()
	full := len(m.tunnels) >= maxTunnels || c.closed
	c.mu.Unlock()
	if full {
		deny(w, http.StatusTooManyRequests, "too many tunnels")
		return
	}
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	conn.SetDeadline(time.Time{})
	brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + wire.TunnelProtocol + "\r\nConnection: Upgrade\r\n\r\n")
	if err := brw.Flush(); err != nil {
		conn.Close()
		return
	}
	t := &tunnel{conn: conn, br: bufio.NewReaderSize(brw.Reader, 32<<10), m: m}
	c.mu.Lock()
	if m.rec.Status != store.MachineApproved || c.closed {
		c.mu.Unlock()
		conn.Close()
		return
	}
	m.tunnels[t] = true
	m.idle = append(m.idle, t)
	c.broadcastLocked()
	c.mu.Unlock()
}

// modelFile serves a registered model file by hash, with range requests so
// an interrupted download resumes.
func (c *Coordinator) modelFile(w http.ResponseWriter, r *http.Request) {
	if _, ok := c.peer(w, r, true); !ok {
		return
	}
	sha := r.PathValue("sha")
	if !wire.ValidSHA256(sha) {
		deny(w, http.StatusNotFound, "no such model")
		return
	}
	var md store.Model
	found := false
	c.mu.Lock()
	for _, m := range c.models {
		if m.SHA256 == sha {
			md, found = m, true
		}
	}
	c.mu.Unlock()
	if !found {
		deny(w, http.StatusNotFound, "no such model")
		return
	}
	f, err := os.Open(md.Path)
	if err != nil {
		c.log.Error("pool: model file missing", "model", md.Name, "error", err)
		deny(w, http.StatusNotFound, "model file missing on the coordinator")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, f)
}
