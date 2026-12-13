package itest

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/pool/agent"
)

// freezer forwards TCP to target; freeze makes every connection open at
// that moment go silent (bytes are swallowed, nothing is closed), as when
// a network path dies without a word.
type freezer struct {
	ln     net.Listener
	target string
	down   atomic.Bool // refuse new connections (closed at once)
	mu     sync.Mutex
	conns  []*frozenPair
	wg     sync.WaitGroup
}

type frozenPair struct {
	a, b   net.Conn
	frozen atomic.Bool
}

func newFreezer(t *testing.T, target string) *freezer {
	f := &freezer{ln: listen(t), target: target}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			a, err := f.ln.Accept()
			if err != nil {
				return
			}
			if f.down.Load() {
				a.Close()
				continue
			}
			b, err := net.Dial("tcp", target)
			if err != nil {
				a.Close()
				continue
			}
			p := &frozenPair{a: a, b: b}
			f.mu.Lock()
			f.conns = append(f.conns, p)
			f.mu.Unlock()
			pipe := func(dst, src net.Conn) {
				defer f.wg.Done()
				buf := make([]byte, 32<<10)
				for {
					n, err := src.Read(buf)
					if n > 0 && !p.frozen.Load() {
						if _, err := dst.Write(buf[:n]); err != nil {
							break
						}
					}
					if err != nil {
						break
					}
				}
				dst.Close()
				src.Close()
			}
			f.wg.Add(2)
			go pipe(a, b)
			go pipe(b, a)
		}
	}()
	t.Cleanup(f.close)
	return f
}

func (f *freezer) addr() string { return f.ln.Addr().String() }

func (f *freezer) freeze() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.conns {
		p.frozen.Store(true)
	}
}

// cut makes the coordinator unreachable: open connections close, new
// ones are closed at once, until restore.
func (f *freezer) cut() {
	f.down.Store(true)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.conns {
		p.a.Close()
		p.b.Close()
	}
}

func (f *freezer) restore() { f.down.Store(false) }

func (f *freezer) close() {
	f.ln.Close()
	f.mu.Lock()
	for _, p := range f.conns {
		p.a.Close()
		p.b.Close()
	}
	f.mu.Unlock()
	f.wg.Wait()
}

// Dead idle tunnels are noticed by the keep-alive and replaced, without a
// request having to find them and without waiting for the heartbeat to
// time out.
func TestSilentlyDeadTunnelsAreReplaced(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) {
		p.MachineTimeout = config.Duration(30 * time.Second) // rule out heartbeat expiry
		p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 1, MaxReplicas: 1}}
	})
	fz := newFreezer(t, c.co.Addr())
	n := c.join("a", agentOpts{approve: true, via: fz.addr(), mutate: func(o *agent.Options) { o.IdleTunnelTimeout = time.Second }})
	id := n.a.MachineID()
	c.startGateway()
	waitFor(t, 10*time.Second, "ready", func() bool { return c.readyCount("m1") == 1 })

	fz.freeze() // every open connection, tunnels included, goes silent
	frozeAt := time.Now()
	waitFor(t, 3*time.Second, "coordinator to drop the dead tunnels", func() bool { return c.view(id).Idle == 0 })
	t.Logf("dead tunnels dropped after %s", time.Since(frozeAt).Round(10*time.Millisecond))
	waitFor(t, 8*time.Second, "fresh tunnels from the agent", func() bool {
		v := c.view(id)
		return v.Idle > 0 && !v.Resting
	})
	t.Logf("replaced after %s", time.Since(frozeAt).Round(10*time.Millisecond))
	before := c.co.Retries()
	rs := c.fire(5, true, 0)
	for _, r := range rs {
		if r.status != 200 || !r.complete {
			t.Fatalf("request after replacement failed: %d %q", r.status, r.body)
		}
	}
	if c.co.Retries() != before {
		t.Error("a request still had to find a dead tunnel")
	}
}

// After a quiet period, a model above its minimum loses replicas again.
func TestQuietPeriodRemovesExtraReplica(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) {
		p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 1, MaxReplicas: 2}}
		p.ScaleDownAfter = config.Duration(time.Second)
	})
	c.join("a", agentOpts{approve: true, slots: 1, tokens: 10, interval: 50 * time.Millisecond})
	c.join("b", agentOpts{approve: true, slots: 1, tokens: 10, interval: 50 * time.Millisecond})
	c.startGateway()
	waitFor(t, 10*time.Second, "one replica", func() bool { return c.readyCount("m1") == 1 })
	rs := c.fire(8, true, 0)
	for _, r := range rs {
		if r.status != 200 || !r.complete {
			t.Fatalf("request failed: %d", r.status)
		}
	}
	waitFor(t, 5*time.Second, "second replica", func() bool { return c.readyCount("m1") == 2 })
	quietFrom := time.Now()
	waitFor(t, 8*time.Second, "scale down to the minimum", func() bool {
		n := 0
		for _, v := range c.co.Machines() {
			n += len(v.Desired) + len(v.Ready)
		}
		return n == 2 // one machine desires and reports it ready
	})
	if q := time.Since(quietFrom); q < 900*time.Millisecond {
		t.Errorf("scaled down after %s, before the quiet period", q)
	}
	if r := c.chat(context.Background(), true); r.status != 200 || !r.complete {
		t.Fatalf("request after scale-down: %d", r.status)
	}
	time.Sleep(1500 * time.Millisecond)
	if n := c.readyCount("m1"); n != 1 {
		t.Errorf("replicas = %d, want the minimum, 1", n)
	}
}
