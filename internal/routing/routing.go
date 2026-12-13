// Package routing turns a request's model name, key and hints into a
// decision: which rule matched, an ordered list of targets, whether fallback
// is allowed, and a reason written for a person.
//
// Model names:
//
//	songbird           the router decides (rules, and the routing table)
//	<backend>/<model>  a backend addressed directly, when routing.allow_direct is on
//	anything else      matched against the rules' match.model
//
// match.model is an exact name or a pattern where '*' matches any run of
// characters ("claude-*", "*"), anchored to the whole name. Rules are tried
// in order and the first match wins, so an exact-name rule beats a pattern
// only by coming first. The routing table applies when the client asked for
// "songbird" or the rule matched by pattern; a name matched exactly, or the
// direct form, is what the client named and is never swapped.
//
// No match is an error, never a guess.
package routing

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/flightway01/songbird/internal/config"
)

// VirtualModel lets the router decide.
const VirtualModel = "songbird"

// RuleDirect is the rule name recorded for direct addressing.
const RuleDirect = "direct"

// ErrNoRoute means no rule matched the request.
var ErrNoRoute = errors.New("no route")

// ErrBadTask means the task hint is not one of build, verify, research.
var ErrBadTask = errors.New("bad task hint")

// Request is what the router looks at. It never sees the body.
type Request struct {
	Protocol  string // "openai" or "anthropic"
	Model     string // as the client sent it
	KeyID     string
	Team      string
	Repo      string // x-songbird-repo, else the key's default
	Task      string // x-songbird-task, already checked with ParseTask
	Streaming bool
}

// Target is one backend and model to try.
type Target struct {
	Backend config.Backend
	Model   string
}

// Name is "<backend>/<model>".
func (t Target) Name() string { return t.Backend.ID + "/" + t.Model }

// Decision is the router's answer.
type Decision struct {
	Rule     string
	Targets  []Target
	Fallback bool // move on to the next target when one is unavailable
	Reason   string
	Table    bool // the first target came from the routing table
	// TableRow says which kind of table row answered: exact,
	// repo_any_task, any_repo_task or any_any; "" when none applied.
	TableRow string
}

// ParseTask checks the x-songbird-task hint. Empty is allowed.
func ParseTask(s string) (string, error) {
	if s == "" || slices.Contains(config.Tasks, s) {
		return s, nil
	}
	return "", fmt.Errorf("%w: %q is not build, verify or research", ErrBadTask, s)
}

// Router decides. It is immutable after New and safe for concurrent use.
type Router struct {
	cfg   *config.Config
	table *Table
}

// New builds a router over a validated config and an optional table.
func New(cfg *config.Config, table *Table) *Router {
	return &Router{cfg: cfg, table: table}
}

// Decide returns the decision for req, or an error wrapping ErrNoRoute.
func (r *Router) Decide(req Request) (Decision, error) {
	if d, ok := r.direct(req); ok {
		return d, nil
	}
	for _, rule := range r.cfg.Routing.Rules {
		if !matches(rule.Match, req) {
			continue
		}
		d := Decision{Rule: rule.Name, Fallback: rule.Fallback == config.FallbackUnavailable}
		for _, t := range rule.Targets {
			b, _ := r.cfg.Backend(t.Backend) // validated at load
			d.Targets = append(d.Targets, Target{Backend: b, Model: t.Model})
		}
		why := rule.Reason
		if why == "" {
			why = "matched"
		}
		d.Reason = fmt.Sprintf("rule %q: %s", rule.Name, why)
		routerChooses := req.Model == VirtualModel || config.IsModelPattern(rule.Match.Model)
		if routerChooses && r.table != nil {
			if cell, row := r.table.lookup(req.Repo, req.Task); row != "" {
				r.applyCell(&d, cell, row, rule.Name, req)
			}
		}
		return d, nil
	}
	return Decision{}, fmt.Errorf("%w for model %q", ErrNoRoute, req.Model)
}

// applyCell puts a table cell's target first, but only if the matched rule
// allows that target: rules say what is allowed, the table chooses among it.
// The rule's other targets follow only when the rule allows fallback. A cell
// outside the rule is ignored and the reason says so in fixed words.
func (r *Router) applyCell(d *Decision, cell TableCell, row, rule string, req Request) {
	want := cell.Target.Backend + "/" + cell.Target.Model
	var first *Target
	for i := range d.Targets {
		if d.Targets[i].Name() == want {
			first = &d.Targets[i]
			break
		}
	}
	if first == nil {
		d.Reason += "; the routing table's answer (" + rowWords[row] + ") names a target this rule does not allow, so it was ignored"
		return
	}
	targets := []Target{*first}
	if d.Fallback {
		for _, t := range d.Targets {
			if t.Name() != want {
				targets = append(targets, t)
			}
		}
	}
	d.Targets = targets
	d.Table = true
	d.TableRow = row
	task := req.Task
	if task == "" {
		task = "not given"
	}
	d.Reason = fmt.Sprintf("table: %s (answered by %s; task %s; rule %q)", cell.Evidence, rowWords[row], task, rule)
}

// direct handles "<backend>/<model>" when allowed and configured.
func (r *Router) direct(req Request) (Decision, bool) {
	if !r.cfg.Routing.AllowDirect {
		return Decision{}, false
	}
	id, model, ok := strings.Cut(req.Model, "/")
	if !ok {
		return Decision{}, false
	}
	b, ok := r.cfg.Backend(id)
	if !ok || !b.Serves(model) {
		return Decision{}, false
	}
	return Decision{
		Rule:    RuleDirect,
		Targets: []Target{{Backend: b, Model: model}},
		Reason:  fmt.Sprintf("direct: the client asked for %s/%s", id, model),
	}, true
}

func matches(m config.Match, req Request) bool {
	return (m.Model == "" || config.MatchModel(m.Model, req.Model)) &&
		(m.Team == "" || m.Team == req.Team) &&
		(m.Repo == "" || m.Repo == req.Repo) &&
		(m.Task == "" || m.Task == req.Task)
}

// FellBack rewrites a reason after a fallback: what failed, and what answered.
func FellBack(reason string, failed []string, answered Target) string {
	return fmt.Sprintf("%s; %s; fell back to %s", reason, strings.Join(failed, "; "), answered.Name())
}

// MaxHeaderReason caps the reason in the x-songbird-reason header.
const MaxHeaderReason = 512

// HeaderSafe makes a reason fit for a response header: printable ASCII
// only (anything else becomes '?'), no line breaks, at most 512 bytes. The
// route record keeps the full text.
func HeaderSafe(s string) string {
	b := make([]byte, 0, min(len(s), MaxHeaderReason))
	for _, r := range s {
		if len(b) >= MaxHeaderReason {
			break
		}
		if r >= 0x20 && r < 0x7f {
			b = append(b, byte(r))
		} else {
			b = append(b, '?')
		}
	}
	return string(b)
}
