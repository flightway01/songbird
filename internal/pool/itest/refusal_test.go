package itest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/pool/agent"
	"github.com/flightway01/songbird/internal/store"
)

func engineUp(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// A revoked machine's agent stops its engines at once, says why and how
// to come back, and exits with ErrRefused.
func TestRevokedAgentStopsEnginesAndExits(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) { p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 1, MaxReplicas: 1}} })
	n := c.join("r", agentOpts{approve: true})
	waitFor(t, 10*time.Second, "ready", func() bool { return c.readyCount("m1") == 1 })
	port := n.enginePort("m1")
	if !engineUp(port) {
		t.Fatal("engine not up")
	}
	if err := c.st.SetMachineStatus(context.Background(), n.a.MachineID(), store.MachineRevoked, time.Now()); err != nil {
		t.Fatal(err)
	}
	revokedAt := time.Now()
	c.co.Sync(context.Background())
	select {
	case <-n.done:
	case <-time.After(5 * time.Second):
		t.Fatal("agent still running after revocation")
	}
	t.Logf("agent exited %s after revocation", time.Since(revokedAt).Round(time.Millisecond))
	if engineUp(port) {
		t.Error("engine still running")
	}
	n.mu.Lock()
	err := n.err
	n.mu.Unlock()
	var re *agent.RefusedError
	if !errors.Is(err, agent.ErrRefused) || !errors.As(err, &re) || re.Expired {
		t.Fatalf("Run returned %v", err)
	}
	logs := c.logs.String()
	if !strings.Contains(logs, "this machine was revoked") || !strings.Contains(logs, "songbird agent join") {
		t.Error("no clear line saying the machine was revoked and how to re-enrol")
	}
}

// An unreachable coordinator is not a refusal: models stay loaded for the
// grace period, are unloaded after it, and come back when the coordinator
// does; the agent keeps running throughout.
func TestUnreachableCoordinatorKeepsThenUnloads(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) { p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 1, MaxReplicas: 1}} })
	fz := newFreezer(t, c.co.Addr())
	grace := 1500 * time.Millisecond
	n := c.join("u", agentOpts{approve: true, via: fz.addr(), mutate: func(o *agent.Options) { o.UnreachableGrace = grace }})
	waitFor(t, 10*time.Second, "ready", func() bool { return c.readyCount("m1") == 1 })
	port := n.enginePort("m1")

	fz.cut()
	cutAt := time.Now()
	time.Sleep(grace / 2)
	if !engineUp(port) {
		t.Fatal("engine stopped before the grace period ended")
	}
	waitFor(t, grace+3*time.Second, "unload after the grace period", func() bool { return !engineUp(port) })
	if d := time.Since(cutAt); d < grace {
		t.Errorf("unloaded after %s, inside the grace period", d)
	}
	select {
	case <-n.done:
		t.Fatal("agent exited on an unreachable coordinator")
	default:
	}
	if !strings.Contains(c.logs.String(), "coordinator unreachable; models unloaded") {
		t.Error("no line saying models were unloaded")
	}

	fz.restore()
	waitFor(t, 15*time.Second, "model back after the coordinator returns", func() bool { return c.readyCount("m1") == 1 })
}
