package itest

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/pool/agent"
	"github.com/flightway01/songbird/internal/record"
)

// recordsFor waits until the gateway has written a record for every result.
func (c *cluster) recordsFor(t *testing.T, rs []result) map[string]record.Record {
	t.Helper()
	var recs map[string]record.Record
	waitFor(t, 5*time.Second, "route records", func() bool {
		recs = c.records()
		for _, r := range rs {
			if _, ok := recs[r.reqID]; !ok {
				return false
			}
		}
		return true
	})
	return recs
}

func (c *cluster) fire(n int, stream bool, gap time.Duration) []result {
	out := make([]result, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = c.chat(context.Background(), stream)
		}()
		time.Sleep(gap)
	}
	wg.Wait()
	return out
}

// Headline 1: three machines answer as one endpoint.
func TestThreeMachinesAnswerAsOne(t *testing.T) {
	c := newCluster(t, nil)
	ids := map[string]bool{}
	for _, name := range []string{"a", "b", "c"} {
		ids[c.join(name, agentOpts{approve: true}).a.MachineID()] = true
	}
	c.startGateway()
	waitFor(t, 10*time.Second, "three ready replicas", func() bool { return c.readyCount("m1") == 3 })

	rs := c.fire(60, true, 0)
	recs := c.recordsFor(t, rs)
	served := map[string]int{}
	for _, r := range rs {
		if r.err != nil || r.status != 200 || !r.complete {
			t.Fatalf("request failed: %d %v %q record %+v", r.status, r.err, r.body, recs[r.reqID])
		}
		rec := recs[r.reqID]
		if !ids[rec.Machine] || rec.Backend != "pool" || rec.BackendKind != "pool" {
			t.Fatalf("record = %+v", rec)
		}
		served[rec.Machine]++
	}
	if len(served) != 3 {
		t.Fatalf("served by %v, want all three machines", served)
	}
	// Not streamed too.
	r := c.chat(context.Background(), false)
	if r.status != 200 || !r.complete {
		t.Fatalf("non-streamed: %d %q", r.status, r.body)
	}
}

// Headline 2: killing one machine mid-traffic loses only the requests in
// flight on it; requests not yet started on it are retried elsewhere;
// everything else is unaffected.
func TestKillingAMachineLosesOnlyItsInFlight(t *testing.T) {
	c := newCluster(t, nil)
	nodes := map[string]*node{}
	for _, name := range []string{"a", "b", "c"} {
		nodes[name] = c.join(name, agentOpts{approve: true, tokens: 20, interval: 40 * time.Millisecond})
	}
	c.startGateway()
	waitFor(t, 10*time.Second, "three ready replicas", func() bool { return c.readyCount("m1") == 3 })
	victim := nodes["b"]
	victimID := victim.a.MachineID()

	var wg sync.WaitGroup
	var mu sync.Mutex
	var rs []result
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := c.chat(context.Background(), true)
			mu.Lock()
			rs = append(rs, r)
			mu.Unlock()
		}()
		if i == 15 {
			waitFor(t, 5*time.Second, "requests in flight on the victim", func() bool {
				e := victim.engine("m1")
				return e != nil && e.InFlight() >= 1
			})
			victim.stop() // abrupt: connections close, engine stops
		}
		time.Sleep(25 * time.Millisecond)
	}
	wg.Wait()
	recs := c.recordsFor(t, rs)
	lost := 0
	for _, r := range rs {
		rec := recs[r.reqID]
		if r.status != 200 {
			t.Errorf("request got %d (%s); requests not started on the dead machine must be retried", r.status, r.body)
			continue
		}
		if !r.complete {
			if rec.Machine != victimID {
				t.Errorf("incomplete answer from %s, not the killed machine", rec.Machine)
			}
			lost++
		}
	}
	if lost == 0 {
		t.Fatal("no request was in flight on the killed machine; the test did not exercise the kill")
	}
	t.Logf("40 requests: %d lost in flight on the killed machine, %d completed", lost, len(rs)-lost)
}

// Headline 3: a laptop whose person becomes active stops receiving new
// requests, finishes what it has, then unloads.
func TestLaptopDrainsWhenPersonReturns(t *testing.T) {
	c := newCluster(t, nil)
	c.join("a", agentOpts{approve: true, tokens: 15, interval: 40 * time.Millisecond})
	c.join("b", agentOpts{approve: true, tokens: 15, interval: 40 * time.Millisecond})
	lap := c.join("lap", agentOpts{approve: true, class: "laptop", tokens: 15, interval: 40 * time.Millisecond})
	lapID := lap.a.MachineID()
	c.startGateway()
	waitFor(t, 10*time.Second, "three ready replicas", func() bool { return c.readyCount("m1") == 3 })

	// Traffic until the laptop has work in flight.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var before []result
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := c.chat(context.Background(), true)
			mu.Lock()
			before = append(before, r)
			mu.Unlock()
		}()
		time.Sleep(10 * time.Millisecond)
	}
	waitFor(t, 5*time.Second, "work on the laptop", func() bool { e := lap.engine("m1"); return e != nil && e.InFlight() > 0 })
	inFlightAtReturn := lap.engine("m1").InFlight()
	lap.presence.Store(agent.Presence{IdleSeconds: 0}) // the person is back
	waitFor(t, 3*time.Second, "coordinator to see the laptop unavailable", func() bool { return !c.view(lapID).Available })

	after := c.fire(20, true, 10*time.Millisecond)
	wg.Wait()
	recs := c.recordsFor(t, append(append([]result{}, before...), after...))
	onLaptop := 0
	for _, r := range before {
		if r.status != 200 || !r.complete {
			t.Errorf("request in flight when the person returned did not finish: %d %q", r.status, r.body)
		}
		if recs[r.reqID].Machine == lapID {
			onLaptop++
		}
	}
	for _, r := range after {
		if r.status != 200 || !r.complete {
			t.Errorf("request after return failed: %d", r.status)
		}
		if recs[r.reqID].Machine == lapID {
			t.Errorf("laptop got a new request after its person returned")
		}
	}
	waitFor(t, 8*time.Second, "laptop to unload", func() bool {
		v := c.view(lapID)
		return len(v.Ready) == 0 && len(v.Desired) == 0
	})
	t.Logf("laptop had %d in flight at return (%d of the early requests), all finished; 20 later requests went elsewhere; then it unloaded", inFlightAtReturn, onLaptop)

	// The person leaves again: the laptop is used again once placement
	// needs it (min replicas 3).
	lap.presence.Store(agent.Presence{IdleSeconds: 1e6})
	waitFor(t, 10*time.Second, "laptop back in service", func() bool { return c.readyCount("m1") == 3 })
}

// Headline 4: a machine that fails to answer in time is rested, skipped
// while resting, and used again afterwards.
func TestRestingMachineIsSkippedAndRecovers(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) {
		p.AnswerTimeout = config.Duration(400 * time.Millisecond)
		p.Cooldown = config.Duration(2 * time.Second)
		p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 2, MaxReplicas: 2}}
	})
	a := c.join("a", agentOpts{approve: true})
	b := c.join("b", agentOpts{approve: true})
	c.startGateway()
	waitFor(t, 10*time.Second, "two ready replicas", func() bool { return c.readyCount("m1") == 2 })
	aID := a.a.MachineID()
	a.engine("m1").Hang.Store(true)

	// Requests until one lands on a, times out and is retried on b.
	var rs []result
	for !c.view(aID).Resting {
		r := c.chat(context.Background(), true)
		if r.status != 200 || !r.complete {
			t.Fatalf("request failed instead of moving on: %d %q", r.status, r.body)
		}
		rs = append(rs, r)
		if len(rs) > 20 {
			t.Fatal("machine a was never rested")
		}
	}
	a.engine("m1").Hang.Store(false)
	// While resting, nothing goes to a.
	during := c.fire(10, true, 20*time.Millisecond)
	recs := c.recordsFor(t, append(rs, during...))
	for _, r := range during {
		if recs[r.reqID].Machine == aID {
			t.Errorf("resting machine got a request")
		}
	}
	for _, r := range rs {
		if recs[r.reqID].Machine == aID {
			t.Errorf("the request that hung on a should have been answered by b")
		}
	}
	// After the cooling-off period a is used again.
	waitFor(t, 5*time.Second, "machine a to recover", func() bool { return !c.view(aID).Resting && c.readyCount("m1") == 2 })
	later := c.fire(10, true, 0)
	recs = c.recordsFor(t, later)
	gotA := false
	for _, r := range later {
		gotA = gotA || recs[r.reqID].Machine == aID
	}
	if !gotA {
		t.Error("recovered machine got no requests")
	}
	_ = b
}

// Headline 5: rising wait time adds a replica.
func TestRisingWaitAddsReplica(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) {
		p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 1, MaxReplicas: 2}}
	})
	a := c.join("a", agentOpts{approve: true, slots: 1, tokens: 10, interval: 50 * time.Millisecond})
	b := c.join("b", agentOpts{approve: true, slots: 1, tokens: 10, interval: 50 * time.Millisecond})
	c.startGateway()
	waitFor(t, 10*time.Second, "one ready replica", func() bool { return c.readyCount("m1") == 1 })
	time.Sleep(300 * time.Millisecond)
	if n := c.readyCount("m1"); n != 1 {
		t.Fatalf("replicas before load = %d, want 1", n)
	}
	rs := c.fire(8, true, 0)
	recs := c.recordsFor(t, rs)
	served := map[string]bool{}
	for _, r := range rs {
		if r.status != 200 || !r.complete {
			t.Fatalf("request failed: %d %q", r.status, r.body)
		}
		served[recs[r.reqID].Machine] = true
	}
	if !served[a.a.MachineID()] || !served[b.a.MachineID()] {
		t.Fatalf("served by %v; the second replica was not added", served)
	}
	if n := c.readyCount("m1"); n != 2 {
		t.Errorf("replicas after load = %d, want 2", n)
	}
}

// A machine that dies while idle leaves stale tunnels behind; the requests
// that pick one are retried on another machine and never fail.
func TestRequestsNotStartedOnADeadMachineAreRetried(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) {
		p.MachineTimeout = config.Duration(5 * time.Second) // the coordinator has not noticed yet
		p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 2, MaxReplicas: 2}}
	})
	a := c.join("a", agentOpts{approve: true})
	c.join("b", agentOpts{approve: true})
	c.startGateway()
	waitFor(t, 10*time.Second, "two ready replicas", func() bool { return c.readyCount("m1") == 2 })
	a.stop()
	rs := c.fire(10, true, 0)
	for _, r := range rs {
		if r.status != 200 || !r.complete {
			t.Fatalf("request failed: %d %q", r.status, r.body)
		}
	}
	if c.co.Retries() == 0 {
		t.Fatal("no request picked the dead machine; the retry was not exercised")
	}
	t.Logf("%d requests retried on another machine, none failed", c.co.Retries())
}
