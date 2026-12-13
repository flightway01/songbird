package coord

import (
	"sort"

	"github.com/flightway01/songbird/internal/pool/wire"
	"github.com/flightway01/songbird/internal/store"
)

// eligibleLocked reports whether placement may put models on m: approved,
// online, and taking pooled requests by its own courtesy rules.
func (c *Coordinator) eligibleLocked(m *machine) bool {
	return m.online && m.rec.Status == store.MachineApproved && m.status.Available && !m.status.Draining
}

// need is the memory a machine must have free for a model.
func (c *Coordinator) need(md store.Model) int64 {
	return int64(float64(md.Size) * c.cfg.SafetyFactor)
}

// spareLocked is the machine's model budget not yet promised to models.
func (c *Coordinator) spareLocked(m *machine) int64 {
	left := m.status.BudgetBytes
	for name := range m.desired {
		left -= c.need(c.models[name])
	}
	return left
}

// readyLocked reports whether m reports model ready.
func readyLocked(m *machine, model string) bool {
	for _, ms := range m.status.Models {
		if ms.Name == model && ms.State == wire.StateReady {
			return true
		}
	}
	return false
}

// placeLocked moves desired state toward the policy:
//
//   - a machine that is no longer eligible holds nothing, so its models are
//     placed elsewhere;
//   - each model has at least min_replicas on eligible machines with the
//     memory for it (most spare memory first);
//   - when requests for a model have waited longer than scale_up_wait and
//     every replica is already ready, one more replica goes on an idle
//     eligible machine, up to max_replicas.
func (c *Coordinator) placeLocked() {
	now := c.now()
	var ids []string
	for id, m := range c.machines {
		ids = append(ids, id)
		if !c.eligibleLocked(m) {
			m.desired = map[string]bool{}
			continue
		}
		for name := range m.desired {
			if _, ok := c.models[name]; !ok {
				delete(m.desired, name)
			}
		}
	}
	sort.Strings(ids)
	var names []string
	for name := range c.models {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		md := c.models[name]
		pol := c.cfg.Policy(name)
		var replicas []*machine
		allReady := true
		for _, id := range ids {
			if m := c.machines[id]; m.desired[name] {
				replicas = append(replicas, m)
				if !readyLocked(m, name) {
					allReady = false
				}
			}
		}
		candidate := func(idleOnly bool) *machine {
			var best *machine
			for _, id := range ids {
				m := c.machines[id]
				if !c.eligibleLocked(m) || m.desired[name] || now.Before(m.failed[name]) {
					continue
				}
				if idleOnly && m.inFlight > 0 {
					continue
				}
				spare := c.spareLocked(m)
				if spare < c.need(md) {
					continue
				}
				if best == nil || spare > c.spareLocked(best) {
					best = m
				}
			}
			return best
		}
		for len(replicas) < pol.MinReplicas {
			m := candidate(false)
			if m == nil {
				break
			}
			m.desired[name] = true
			replicas = append(replicas, m)
			c.log.Info("pool: placing model", "model", name, "machine", m.id, "why", "below min_replicas")
		}
		busy := c.waitingTooLongLocked(name)
		if _, seen := c.lastBusy[name]; busy || !seen {
			c.lastBusy[name] = now
		}
		if allReady && len(replicas) < pol.MaxReplicas && busy {
			if m := candidate(true); m != nil {
				m.desired[name] = true
				c.log.Info("pool: adding a replica", "model", name, "machine", m.id,
					"why", "requests waited longer than "+c.cfg.ScaleUpWait.String())
				delete(c.longWait, name)
			}
		}
		// Scale down: after a quiet period, drop one replica above the
		// minimum, from a machine with nothing in flight (laptops first, so
		// people get their machines back), then start a new quiet period.
		if len(replicas) > pol.MinReplicas && now.Sub(c.lastBusy[name]) >= c.cfg.ScaleDownAfter.D() {
			var drop *machine
			for _, m := range replicas {
				if m.inFlight > 0 {
					continue
				}
				if drop == nil || (m.status.Class == wire.ClassLaptop && drop.status.Class != wire.ClassLaptop) {
					drop = m
				}
			}
			if drop != nil {
				delete(drop.desired, name)
				c.lastBusy[name] = now
				c.log.Info("pool: removing a replica", "model", name, "machine", drop.id,
					"why", "no request waited longer than "+c.cfg.ScaleUpWait.String()+" for "+c.cfg.ScaleDownAfter.String())
			}
		}
	}
}

// waitingTooLongLocked reports whether a request for model is waiting, or
// recently waited, longer than scale_up_wait.
func (c *Coordinator) waitingTooLongLocked(model string) bool {
	now := c.now()
	limit := c.cfg.ScaleUpWait.D()
	for _, since := range c.waiting[model] {
		if now.Sub(since) > limit {
			return true
		}
	}
	at, ok := c.longWait[model]
	return ok && now.Sub(at) < 5*limit
}
