package coord

import (
	"io"
	"net/http"
	"time"

	"github.com/flightway01/songbird/internal/pool/wire"
)

// keepAlive checks every idle tunnel with a ping the agent answers itself.
// A tunnel that does not answer is closed, so a machine that vanished
// without closing its connections is noticed within tunnel_keepalive plus
// the ping timeout, not when a request finds it. When a machine's last idle
// tunnel fails it is rested, since the machine is most likely gone.
func (c *Coordinator) keepAlive() {
	c.mu.Lock()
	var batch []*tunnel
	for _, m := range c.machines {
		batch = append(batch, m.idle...)
		m.idle = nil // being checked: not handed to requests meanwhile
	}
	c.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	timeout := min(2*time.Second, c.cfg.TunnelKeepAlive.D())
	done := make(chan struct{}, len(batch))
	for _, t := range batch {
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			ok := ping(t, timeout)
			c.mu.Lock()
			m := t.m
			switch {
			case ok && m.tunnels[t] && !c.closed:
				m.idle = append(m.idle, t)
			default:
				t.conn.Close()
				delete(m.tunnels, t)
				if !ok && len(m.idle) == 0 && m.online && !c.closed && c.now().After(m.restUntil) {
					m.restUntil = c.now().Add(c.cfg.Cooldown.D())
					c.log.Warn("pool: resting machine", "machine", m.id, "why", "idle tunnel did not answer a keep-alive check", "for", c.cfg.Cooldown.String())
				}
			}
			c.broadcastLocked()
			c.mu.Unlock()
			done <- struct{}{}
		}()
	}
	for range batch {
		<-done
	}
}

// ping sends one keep-alive request down an idle tunnel.
func ping(t *tunnel, timeout time.Duration) bool {
	req, _ := http.NewRequest(http.MethodGet, "http://machine"+wire.PathPing, nil)
	t.conn.SetDeadline(time.Now().Add(timeout))
	defer t.conn.SetDeadline(time.Time{})
	if err := req.Write(t.conn); err != nil {
		return false
	}
	resp, err := http.ReadResponse(t.br, req)
	if err != nil {
		return false
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	return resp.StatusCode == http.StatusNoContent && !resp.Close
}
