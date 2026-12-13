package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/flightway01/songbird/internal/pool/wire"
)

// tunnelListener hands tunnel connections to the agent's HTTP server: once
// a tunnel is upgraded, the agent serves HTTP on it.
type tunnelListener struct {
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
}

func newTunnelListener() *tunnelListener {
	return &tunnelListener{ch: make(chan net.Conn), done: make(chan struct{})}
}

func (l *tunnelListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *tunnelListener) push(c net.Conn) bool {
	select {
	case l.ch <- c:
		return true
	case <-l.done:
		return false
	}
}

func (l *tunnelListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *tunnelListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// bufConn is a connection whose first bytes may already sit in a reader.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// tunnelState keeps count of idle and busy tunnels.
func (a *Agent) tunnelState(c net.Conn, st http.ConnState) {
	a.tmu.Lock()
	switch st {
	case http.StateClosed, http.StateHijacked:
		delete(a.tunnels, c)
	default:
		a.tunnels[c] = st
	}
	a.tmu.Unlock()
	select {
	case a.tunWake <- struct{}{}:
	default:
	}
}

// tunnelLoop keeps IdleTunnels tunnels waiting, up to MaxTunnels in all,
// while the machine is approved.
func (a *Agent) tunnelLoop(ctx context.Context) {
	const minBackoff = 200 * time.Millisecond
	backoff := minBackoff // guarded by a.tmu
	for {
		a.mu.Lock()
		approved := a.approved
		a.mu.Unlock()
		a.tmu.Lock()
		idle := a.dialing
		for _, st := range a.tunnels {
			if st == http.StateNew || st == http.StateIdle {
				idle++
			}
		}
		total := len(a.tunnels) + a.dialing
		want := approved && idle < a.o.IdleTunnels && total < a.o.MaxTunnels && time.Since(a.lastFail) > backoff
		if want {
			a.dialing++
		}
		wait := backoff
		a.tmu.Unlock()
		if want {
			a.wg.Add(1)
			go func() {
				defer a.wg.Done()
				err := a.dialTunnel(ctx)
				a.tmu.Lock()
				a.dialing--
				if err != nil {
					a.lastFail = time.Now()
					backoff = min(backoff*2, 10*time.Second)
				} else {
					backoff = minBackoff
				}
				a.tmu.Unlock()
				if err != nil && ctx.Err() == nil {
					a.log.Debug("agent: tunnel failed", "error", err)
					if _, refused := a.refusal(err); refused {
						a.kickHeartbeat() // let the heartbeat confirm it and stop at once
					}
				}
				select {
				case a.tunWake <- struct{}{}:
				default:
				}
			}()
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-a.tunWake:
		case <-time.After(wait):
		}
	}
}

// dialTunnel opens one tunnel: an HTTP request the coordinator upgrades,
// after which this side serves HTTP on the connection.
func (a *Agent) dialTunnel(ctx context.Context) error {
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}, Config: a.tlsConfig()}
	conn, err := d.DialContext(ctx, "tcp", a.st.Coordinator)
	if err != nil {
		return err
	}
	req, _ := http.NewRequest(http.MethodGet, a.url(wire.PathTunnel), nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", wire.TunnelProtocol)
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := req.Write(conn); err != nil {
		conn.Close()
		return err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()
		conn.Close()
		return fmt.Errorf("tunnel refused: %d", resp.StatusCode)
	}
	conn.SetDeadline(time.Time{})
	bc := &bufConn{Conn: conn, r: br}
	if !a.ln.push(bc) {
		conn.Close()
		return errors.New("agent stopping")
	}
	return nil
}

// allowedPaths are the only things reachable through a tunnel: the model
// endpoints of the local engine, nothing else on the machine.
var allowedPaths = map[string]bool{"/v1/chat/completions": true, "/v1/completions": true, "/v1/embeddings": true}

// forwardHeaders are the request headers the engine sees.
var forwardHeaders = []string{"Content-Type", "Accept", "Content-Length"}

func refuse(w http.ResponseWriter, why string) {
	w.Header().Set(wire.HeaderRefused, why)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	fmt.Fprintf(w, `{"error":{"message":%q}}`, why)
}

// proxyHandler is what the coordinator reaches through a tunnel: a reverse
// proxy to the local engine for the model named in the request, on a fixed
// list of paths.
func (a *Agent) proxyHandler() http.Handler {
	rp := &httputil.ReverseProxy{
		Transport:     a.engineTransport,
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(a.log.Handler(), slog.LevelDebug),
		Rewrite: func(pr *httputil.ProxyRequest) {
			port := pr.In.Context().Value(portKey{}).(int)
			pr.SetURL(&url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(port)})
			h := http.Header{}
			for _, k := range forwardHeaders {
				if v := pr.In.Header.Get(k); v != "" {
					h.Set(k, v)
				}
			}
			pr.Out.Header = h
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				a.log.Warn("agent: engine request failed", "error", err)
			}
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == wire.PathPing {
			w.WriteHeader(http.StatusNoContent) // answered here; the engine is not involved
			return
		}
		if r.Method != http.MethodPost || !allowedPaths[r.URL.Path] {
			http.NotFound(w, r)
			return
		}
		model := r.Header.Get(wire.HeaderModel)
		a.mu.Lock()
		e := a.engines[model]
		ok := a.available && !a.draining && e != nil
		var port int
		if ok {
			port, ok = e.readyPort()
		}
		if !ok {
			why := "model not loaded"
			if !a.available || a.draining {
				why = "machine is not taking pooled requests"
			}
			a.mu.Unlock()
			refuse(w, why)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		token := new(int)
		a.reqs[token] = cancel
		a.inFlight++
		a.mu.Unlock()
		defer func() {
			cancel()
			a.mu.Lock()
			delete(a.reqs, token)
			a.inFlight--
			draining := a.draining
			a.mu.Unlock()
			if draining {
				a.kickHeartbeat()
			}
		}()
		// Read the whole request first. Otherwise the server may discard
		// the unread rest of it when the answer's header goes out, while
		// the proxy is still sending it to the engine, and the engine
		// connection breaks.
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		if err != nil || len(body) > maxBody {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		out := r.WithContext(context.WithValue(ctx, portKey{}, port))
		out.Body = io.NopCloser(bytes.NewReader(body))
		out.ContentLength = int64(len(body))
		rp.ServeHTTP(w, out)
	})
}

type portKey struct{}

// maxBody bounds a request through a tunnel.
const maxBody = 64 << 20
