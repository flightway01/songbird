package config

import (
	"fmt"
	"net"
	"regexp"
	"time"
)

// KindPool is a backend served by the compute pool: the company's own
// machines, reached through the coordinator. It speaks the OpenAI style on
// the wire.
const KindPool = "pool"

// Protocol returns the wire protocol of the backend: "openai" or
// "anthropic". A pool backend speaks the OpenAI style.
func (b Backend) Protocol() string {
	if b.Kind == KindPool {
		return KindOpenAI
	}
	return b.Kind
}

// Pool configures the coordinator, which runs inside `songbird serve` when
// enabled. Machines dial out to Listen over mutual TLS; nothing dials in to
// a machine.
type Pool struct {
	Enabled bool `yaml:"enabled"`
	// Listen is the agent-facing address, separate from server.listen. It
	// always speaks TLS with a certificate from the pool's own authority.
	Listen string `yaml:"listen"`
	// Advertise is the address printed in join commands. Default: Listen.
	Advertise string `yaml:"advertise"`
	// HeartbeatInterval is how often agents report status.
	HeartbeatInterval Duration `yaml:"heartbeat_interval"`
	// MachineTimeout without a heartbeat marks a machine offline and moves
	// its models elsewhere.
	MachineTimeout Duration `yaml:"machine_timeout"`
	// CertTTL is the life of a machine certificate. Agents renew at half.
	CertTTL Duration `yaml:"cert_ttl"`
	// AnswerTimeout is how long a machine may take to send response
	// headers; one that does not is rested for Cooldown.
	AnswerTimeout Duration `yaml:"answer_timeout"`
	Cooldown      Duration `yaml:"cooldown"`
	// QueueWait is how long a request waits for a free slot when every
	// ready machine is busy, before the pool answers "unavailable".
	QueueWait Duration `yaml:"queue_wait"`
	// ScaleUpWait: when requests for a model wait longer than this, one more
	// replica is placed on an idle eligible machine, up to max_replicas.
	ScaleUpWait Duration `yaml:"scale_up_wait"`
	// ScaleDownAfter: a model with more than min_replicas loses one replica
	// (on a machine with nothing in flight) after this long with no request
	// waiting past scale_up_wait; then the quiet period starts again.
	ScaleDownAfter Duration `yaml:"scale_down_after"`
	// TunnelKeepAlive is how often each idle tunnel is checked, so a dead one
	// is noticed and replaced without a request having to find it.
	TunnelKeepAlive Duration `yaml:"tunnel_keepalive"`
	// SafetyFactor multiplies a model's file size to get the memory a
	// machine needs to load it.
	SafetyFactor float64 `yaml:"safety_factor"`
	// Models sets replica counts per model name (registered with `songbird
	// models add`). A registered model not listed gets 1 to MaxReplicas.
	Models      []PoolModel `yaml:"models"`
	MaxReplicas int         `yaml:"max_replicas"`
}

// PoolModel is the replica policy for one model.
type PoolModel struct {
	Name        string `yaml:"name"`
	MinReplicas int    `yaml:"min_replicas"`
	MaxReplicas int    `yaml:"max_replicas"`
	// Context is the tokens of context each request gets (prompt plus
	// answer). The agent sizes the engine for it at every slot, and
	// placement counts its memory.
	Context int `yaml:"context"`
}

// DefaultPoolContext is the context per request when a model sets none.
const DefaultPoolContext = 8192

// Context limits, in tokens per request.
const (
	MinPoolContext = 512
	MaxPoolContext = 1 << 20
)

// DefaultPool holds the pool defaults.
func DefaultPool() Pool {
	return Pool{
		Listen:            "127.0.0.1:8443",
		HeartbeatInterval: Duration(3 * time.Second),
		MachineTimeout:    Duration(10 * time.Second),
		CertTTL:           Duration(24 * time.Hour),
		AnswerTimeout:     Duration(60 * time.Second),
		Cooldown:          Duration(30 * time.Second),
		QueueWait:         Duration(30 * time.Second),
		ScaleUpWait:       Duration(2 * time.Second),
		ScaleDownAfter:    Duration(10 * time.Minute),
		TunnelKeepAlive:   Duration(5 * time.Second),
		SafetyFactor:      1.3,
		MaxReplicas:       3,
	}
}

// AdvertiseAddr is the address agents are told to dial.
func (p Pool) AdvertiseAddr() string {
	if p.Advertise != "" {
		return p.Advertise
	}
	return p.Listen
}

// Policy returns the replica policy for a model name.
func (p Pool) Policy(name string) PoolModel {
	for _, m := range p.Models {
		if m.Name == name {
			return m
		}
	}
	return PoolModel{Name: name, MinReplicas: 1, MaxReplicas: p.MaxReplicas, Context: DefaultPoolContext}
}

var poolModelNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

// ValidPoolModelName reports whether s may name a pool model.
func ValidPoolModelName(s string) bool { return poolModelNameRe.MatchString(s) }

func (p *Pool) normalize() {
	for i := range p.Models {
		m := &p.Models[i]
		if m.MinReplicas == 0 && m.MaxReplicas == 0 {
			m.MinReplicas = 1 // neither given; an explicit min_replicas: 0 stays 0
		}
		if m.MaxReplicas == 0 {
			m.MaxReplicas = max(m.MinReplicas, p.MaxReplicas)
		}
		if m.Context == 0 {
			m.Context = DefaultPoolContext
		}
	}
}

func (p Pool) validate(add func(path, format string, args ...any)) {
	if !p.Enabled {
		return
	}
	for _, a := range []struct{ name, v string }{{"listen", p.Listen}, {"advertise", p.Advertise}} {
		if a.v == "" && a.name == "advertise" {
			continue
		}
		if _, port, err := net.SplitHostPort(a.v); err != nil || port == "" {
			add("pool."+a.name, "must be host:port, got %q", a.v)
		}
	}
	for _, d := range []struct {
		name string
		v    Duration
	}{
		{"heartbeat_interval", p.HeartbeatInterval}, {"machine_timeout", p.MachineTimeout},
		{"cert_ttl", p.CertTTL}, {"answer_timeout", p.AnswerTimeout}, {"cooldown", p.Cooldown},
		{"queue_wait", p.QueueWait}, {"scale_up_wait", p.ScaleUpWait},
		{"scale_down_after", p.ScaleDownAfter}, {"tunnel_keepalive", p.TunnelKeepAlive},
	} {
		if d.v <= 0 {
			add("pool."+d.name, "must be positive")
		}
	}
	if p.MachineTimeout > 0 && p.MachineTimeout < 2*p.HeartbeatInterval {
		add("pool.machine_timeout", "must be at least twice heartbeat_interval")
	}
	if p.CertTTL > 0 && p.CertTTL < Duration(time.Minute) {
		add("pool.cert_ttl", "must be at least 1m")
	}
	if p.SafetyFactor < 1 {
		add("pool.safety_factor", "must be at least 1")
	}
	if p.MaxReplicas <= 0 {
		add("pool.max_replicas", "must be positive")
	}
	seen := map[string]bool{}
	for i, m := range p.Models {
		path := fmt.Sprintf("pool.models[%d]", i)
		if !ValidPoolModelName(m.Name) {
			add(path+".name", "%q must be 1 to 64 letters, digits, dots, colons, dashes or underscores", m.Name)
		}
		if seen[m.Name] {
			add(path+".name", "duplicate model %q", m.Name)
		}
		seen[m.Name] = true
		if m.Context != 0 && (m.Context < MinPoolContext || m.Context > MaxPoolContext) { // 0: the default
			add(path+".context", "must be %d to %d tokens per request, got %d", MinPoolContext, MaxPoolContext, m.Context)
		}
		if m.MinReplicas < 0 || m.MaxReplicas < m.MinReplicas {
			add(path, "need 0 <= min_replicas <= max_replicas")
		}
	}
}
