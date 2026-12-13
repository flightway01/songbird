// Package wire holds what the coordinator and the agent say to each other:
// paths, headers and message types, plus the rules that turn what a machine
// reports into values safe to keep.
//
// Everything a machine sends is untrusted. Text fields are cut to a fixed
// character set and length on arrival (Clean), names and hashes must match
// a fixed pattern or are dropped, and enumerations are checked against
// their fixed lists. Nothing a machine chose is ever written to the route
// record or a response header; the machine id the coordinator records is
// the one it issued in the machine's certificate.
package wire

import (
	"regexp"
	"strings"
)

// Paths on the coordinator's agent-facing listener.
const (
	PathJoin      = "/pool/v1/join"
	PathRenew     = "/pool/v1/renew"
	PathHeartbeat = "/pool/v1/heartbeat"
	PathTunnel    = "/pool/v1/tunnel"
	PathModels    = "/pool/v1/models/" // + sha256
)

// PathPing is answered by the agent itself on a tunnel (204, nothing
// behind it), so the coordinator can check idle tunnels cheaply.
const PathPing = "/_songbird/ping"

// TunnelProtocol is the Upgrade token for a tunnel connection.
const TunnelProtocol = "songbird-tunnel/1"

// ServerName is the name in the coordinator's certificate that agents
// check, whatever address they dial.
const ServerName = "songbird-coordinator"

// Headers on requests sent down a tunnel and their answers.
const (
	// HeaderModel names the pool model a request is for (set by the
	// coordinator; the agent proxies to that model's engine).
	HeaderModel = "X-Songbird-Pool-Model"
	// HeaderRefused is set by an agent that did not take a request (it is
	// draining, or the model is not loaded); the coordinator then tries
	// another machine.
	HeaderRefused = "X-Songbird-Pool-Refused"
)

// Machine classes.
const (
	ClassServer = "server"
	ClassLaptop = "laptop"
)

// Model states an agent reports.
const (
	StateFetching = "fetching"
	StateLoading  = "loading"
	StateReady    = "ready"
	StateFailed   = "failed"
)

// JoinRequest is sent once, with the invite token, to enrol.
type JoinRequest struct {
	Token    string `json:"token"`
	CSR      string `json:"csr"` // PEM certificate signing request
	Name     string `json:"name"`
	Hostname string `json:"hostname"`
	Class    string `json:"class"`
}

// JoinResponse carries the machine's identity and first certificate.
type JoinResponse struct {
	MachineID string `json:"machine_id"`
	Status    string `json:"status"`
	Cert      string `json:"cert"` // PEM
	CA        string `json:"ca"`   // PEM
}

// RenewRequest asks for a new certificate over mutual TLS.
type RenewRequest struct {
	CSR string `json:"csr"`
}

// RenewResponse is the new certificate.
type RenewResponse struct {
	Cert string `json:"cert"`
}

// ModelStatus is one model on a machine.
type ModelStatus struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	State  string `json:"state"`
	Error  string `json:"error,omitempty"`
	// Context is the tokens of context each request gets as served.
	Context int `json:"context,omitempty"`
}

// Status is what a heartbeat carries up.
type Status struct {
	Name        string `json:"name"`
	Hostname    string `json:"hostname"`
	Class       string `json:"class"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	CPU         string `json:"cpu"`
	Cores       int    `json:"cores"`
	Accelerator string `json:"accelerator,omitempty"`
	MemoryBytes int64  `json:"memory_bytes"`
	FreeBytes   int64  `json:"free_memory_bytes"`
	// BudgetBytes is the memory the agent lets models use.
	BudgetBytes int64 `json:"budget_bytes"`

	// IdleSeconds since the person's last input; -1 when unknown.
	IdleSeconds float64 `json:"idle_seconds"`
	OnBattery   bool    `json:"on_battery"`
	// Available is the agent's own courtesy decision: it takes pooled
	// requests now. Reason says why not.
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	Draining  bool   `json:"draining"`

	Models   []ModelStatus `json:"models"`
	InFlight int           `json:"in_flight"`
	// Slots is how many requests the machine runs at once.
	Slots int `json:"slots"`
}

// DesiredModel is a model the coordinator wants loaded.
type DesiredModel struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	// Context is the tokens of context each request must get; the agent
	// starts the engine with this times its slot count.
	Context int `json:"context"`
}

// MaxContext caps a context a machine reports or is asked for.
const MaxContext = 1 << 20

// Desired is what a heartbeat answer carries down.
type Desired struct {
	Status string         `json:"status"` // pending | approved
	Models []DesiredModel `json:"models"`
	// HeartbeatMS is the interval the coordinator wants.
	HeartbeatMS int64 `json:"heartbeat_ms"`
}

// Limits on what a machine may report.
const (
	MaxText   = 64
	MaxError  = 200
	MaxModels = 32
)

var (
	nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
	shaRe  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	idRe   = regexp.MustCompile(`^m-[0-9a-f]{12}$`)
)

// ValidModelName reports whether s may name a model.
func ValidModelName(s string) bool { return nameRe.MatchString(s) }

// ValidSHA256 reports whether s is a lowercase hex SHA-256.
func ValidSHA256(s string) bool { return shaRe.MatchString(s) }

// ValidMachineID reports whether s has the form the coordinator issues.
func ValidMachineID(s string) bool { return idRe.MatchString(s) }

// Clean keeps only letters, digits, space and ._:/()+@,=- (anything else
// becomes '_'), collapses to one line and cuts to n bytes.
func Clean(s string, n int) string {
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= n {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case strings.ContainsRune(" ._:/()+@,=-", r):
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return strings.TrimSpace(b.String())
}

// Sanitize makes a status from a machine safe to keep: text cleaned,
// enumerations checked, models with a bad name, hash or state dropped,
// numbers clamped.
func (s *Status) Sanitize() {
	s.Name = Clean(s.Name, MaxText)
	s.Hostname = Clean(s.Hostname, MaxText)
	s.OS = Clean(s.OS, 16)
	s.Arch = Clean(s.Arch, 16)
	s.CPU = Clean(s.CPU, MaxText)
	s.Accelerator = Clean(s.Accelerator, MaxText)
	s.Reason = Clean(s.Reason, MaxText)
	if s.Class != ClassLaptop {
		s.Class = ClassServer
	}
	s.Cores = clamp(s.Cores, 0, 4096)
	s.Slots = clamp(s.Slots, 1, 256)
	s.InFlight = clamp(s.InFlight, 0, 1<<16)
	for _, p := range []*int64{&s.MemoryBytes, &s.FreeBytes, &s.BudgetBytes} {
		if *p < 0 {
			*p = 0
		}
	}
	var keep []ModelStatus
	for _, m := range s.Models {
		if len(keep) == MaxModels {
			break
		}
		if !ValidModelName(m.Name) || !ValidSHA256(m.SHA256) {
			continue
		}
		switch m.State {
		case StateFetching, StateLoading, StateReady, StateFailed:
		default:
			continue
		}
		m.Error = Clean(m.Error, MaxError)
		m.Context = clamp(m.Context, 0, MaxContext)
		keep = append(keep, m)
	}
	s.Models = keep
}

func clamp(v, lo, hi int) int { return min(max(v, lo), hi) }
