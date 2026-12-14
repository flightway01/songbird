// Package report reads route records and says what happened and what it
// cost: where requests went, for whom, how fast, what failed, how they were
// routed, and their price set against one reference model.
//
// It reads records as a stream, one line at a time, in bounded memory:
// totals, fixed-bucket histograms, and per-group totals capped at MaxGroups
// groups per section (the rest are summed as "(other)").
package report

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/flightway01/songbird/internal/config"
)

// MaxGroups caps the groups kept in one section; further groups are summed
// as Other.
const MaxGroups = 1000

// Other names the group that holds everything past MaxGroups.
const Other = "(other)"

// MaxLine is the longest record line read; longer lines count as bad.
const MaxLine = 1 << 20

// maxBadExamples is how many bad line numbers are listed.
const maxBadExamples = 5

// Options filter the records and set the reference model.
type Options struct {
	Since, Until time.Time // zero means open
	Team, Repo   string    // empty means any
	// Config gives prices; nil means everything is unpriced.
	Config *config.Config
	// Reference is "backend/model"; empty means the frontier model with the
	// highest output price in the config.
	Reference string
}

// Source is one input, named for the bad-line report.
type Source struct {
	Name string
	R    io.Reader
}

// line is the part of a route record the report reads.
type line struct {
	Time         time.Time `json:"time"`
	Endpoint     string    `json:"endpoint"`
	Team         string    `json:"team"`
	Repo         string    `json:"repo"`
	Task         string    `json:"task"`
	TaskSource   string    `json:"task_source"`
	Rule         string    `json:"rule"`
	Where        string    `json:"where"`
	Backend      string    `json:"backend"`
	Model        string    `json:"model"`
	TableRow     string    `json:"table_row"`
	Affinity     string    `json:"affinity"`
	FellBackFrom []string  `json:"fell_back_from"`
	Status       int       `json:"status"`
	FirstByteMS  *int64    `json:"first_byte_ms"`
	TotalMS      int64     `json:"total_ms"`
	TokensIn     int64     `json:"tokens_in"`
	TokensOut    int64     `json:"tokens_out"`
	CacheRead    int64     `json:"tokens_cache_read"`
	CacheWrite   int64     `json:"tokens_cache_write"`
	ErrorClass   string    `json:"error_class"`
}

// Usage is requests and tokens. TokensIn includes cached input tokens;
// CacheRead and CacheWrite show them apart.
type Usage struct {
	Requests   int64 `json:"requests"`
	Errors     int64 `json:"errors"`
	TokensIn   int64 `json:"tokens_in"`
	TokensOut  int64 `json:"tokens_out"`
	CacheRead  int64 `json:"tokens_cache_read"`
	CacheWrite int64 `json:"tokens_cache_write"`
}

func (u *Usage) add(l *line) {
	u.Requests++
	if l.ErrorClass != "" || l.Status >= 400 {
		u.Errors++
	}
	u.TokensIn += l.TokensIn
	u.TokensOut += l.TokensOut
	u.CacheRead += l.CacheRead
	u.CacheWrite += l.CacheWrite
}

// Group is one row of a section.
type Group struct {
	Name string `json:"name"`
	Usage
}

// groups sums usage per name, keeping at most MaxGroups names.
type groups struct {
	m     map[string]*Usage
	other Usage
}

func (g *groups) add(name string, l *line) {
	if g.m == nil {
		g.m = map[string]*Usage{}
	}
	u, ok := g.m[name]
	if !ok {
		if len(g.m) >= MaxGroups {
			g.other.add(l)
			return
		}
		u = &Usage{}
		g.m[name] = u
	}
	u.add(l)
}

// list returns the groups, most requests first, then by name; Other last.
func (g *groups) list() []Group {
	out := make([]Group, 0, len(g.m)+1)
	for n, u := range g.m {
		out = append(out, Group{Name: n, Usage: *u})
	}
	slices.SortFunc(out, func(a, b Group) int {
		if a.Requests != b.Requests {
			return int(b.Requests - a.Requests)
		}
		return strings.Compare(a.Name, b.Name)
	})
	if g.other.Requests > 0 {
		out = append(out, Group{Name: Other, Usage: g.other})
	}
	return out
}

// counts tallies names, capped like groups.
type counts struct {
	m     map[string]int64
	other int64
}

func (c *counts) add(name string) {
	if c.m == nil {
		c.m = map[string]int64{}
	}
	if _, ok := c.m[name]; !ok && len(c.m) >= MaxGroups {
		c.other++
		return
	}
	c.m[name]++
}

// Count is a name and how many.
type Count struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
}

func (c *counts) list() []Count {
	out := make([]Count, 0, len(c.m)+1)
	for n, v := range c.m {
		out = append(out, Count{n, v})
	}
	slices.SortFunc(out, func(a, b Count) int {
		if a.Count != b.Count {
			return int(b.Count - a.Count)
		}
		return strings.Compare(a.Name, b.Name)
	})
	if c.other > 0 {
		out = append(out, Count{Other, c.other})
	}
	return out
}

// Latency is time to first byte and total time for one `where`, in ms.
type Latency struct {
	Where        string  `json:"where"`
	Requests     int64   `json:"requests"`
	FirstByteP50 float64 `json:"first_byte_p50_ms"`
	FirstByteP95 float64 `json:"first_byte_p95_ms"`
	TotalP50     float64 `json:"total_p50_ms"`
	TotalP95     float64 `json:"total_p95_ms"`
}

// Cost is the spend for one backend and model.
type Cost struct {
	Target    string  `json:"target"` // backend/model
	Requests  int64   `json:"requests"`
	Spend     float64 `json:"spend"`
	Reference float64 `json:"at_reference"`
}

// Unpriced is a backend and model with no price, and its requests.
type Unpriced struct {
	Target   string `json:"target"`
	Requests int64  `json:"requests"`
}

// Report is the whole result.
type Report struct {
	Sources  []string  `json:"sources"`
	First    time.Time `json:"first,omitzero"`
	Last     time.Time `json:"last,omitzero"`
	Requests int64     `json:"requests"`
	Filtered int64     `json:"filtered_out"`
	BadLines int64     `json:"bad_lines"`
	BadAt    []string  `json:"bad_line_examples,omitempty"`
	Total    Usage     `json:"total"`

	ByWhere   []Group   `json:"by_where"`
	ByTeam    []Group   `json:"by_team"`
	ByRepo    []Group   `json:"by_repo"`
	ByTask    []Group   `json:"by_task"`
	ByTarget  []Group   `json:"by_backend_model"`
	Errors    []Count   `json:"errors_by_class"`
	Latency   []Latency `json:"latency"`
	TableRows []Count   `json:"table_rows"`
	Rules     []Count   `json:"rules"`
	Routing   struct {
		Conversations int64 `json:"conversations_started"`
		Kept          int64 `json:"affinity_kept"`
		Moved         int64 `json:"affinity_moved"`
		FellBack      int64 `json:"fell_back"`
	} `json:"routing"`

	Currency       string     `json:"currency_note"`
	Costs          []Cost     `json:"costs"`
	Spend          float64    `json:"spend"`
	ReferenceName  string     `json:"reference,omitempty"`
	ReferenceNote  string     `json:"reference_note,omitempty"`
	AtReference    float64    `json:"at_reference"`
	Saved          float64    `json:"saved"`
	PricedRequests int64      `json:"priced_requests"`
	Unpriced       []Unpriced `json:"unpriced"`
	PercentileErr  string     `json:"percentile_error"`
}

// ErrNoReference means the reference model given has no price.
var ErrNoReference = errors.New("reference model has no price")

// Build reads every source and returns the report.
func Build(sources []Source, o Options) (*Report, error) {
	ref, refName, err := reference(o)
	if err != nil {
		return nil, err
	}
	r := &Report{ReferenceName: refName, PercentileErr: PercentileError,
		Currency: "costs are in the currency of backends[].prices, per million tokens"}
	var where, team, repo, task, target groups
	var errs, rows, rules counts
	ttfb := map[string]*Histogram{}
	total := map[string]*Histogram{}
	costs := map[string]*Cost{}
	unpriced := map[string]int64{}
	for _, src := range sources {
		r.Sources = append(r.Sources, src.Name)
		br := bufio.NewReaderSize(src.R, 64<<10)
		for n := 1; ; n++ {
			b, err := readLine(br)
			if err == io.EOF {
				break
			}
			if err != nil && !errors.Is(err, errLongLine) {
				return nil, fmt.Errorf("%s: %w", src.Name, err)
			}
			if err == nil && len(bytes.TrimSpace(b)) == 0 {
				continue
			}
			var l line
			if err != nil || json.Unmarshal(b, &l) != nil || l.Time.IsZero() {
				r.BadLines++
				if len(r.BadAt) < maxBadExamples {
					r.BadAt = append(r.BadAt, fmt.Sprintf("%s:%d", src.Name, n))
				}
				continue
			}
			if (!o.Since.IsZero() && l.Time.Before(o.Since)) || (!o.Until.IsZero() && !l.Time.Before(o.Until)) ||
				(o.Team != "" && l.Team != o.Team) || (o.Repo != "" && l.Repo != o.Repo) {
				r.Filtered++
				continue
			}
			r.Requests++
			if r.First.IsZero() || l.Time.Before(r.First) {
				r.First = l.Time
			}
			if l.Time.After(r.Last) {
				r.Last = l.Time
			}
			r.Total.add(&l)
			w := orNone(l.Where, "(not routed)")
			where.add(w, &l)
			team.add(orNone(l.Team, "(no team)"), &l)
			repo.add(orNone(l.Repo, "(no repo)"), &l)
			task.add(taskName(l.Task, l.TaskSource), &l)
			if l.Backend != "" {
				target.add(l.Backend+"/"+l.Model, &l)
			}
			if l.ErrorClass != "" {
				errs.add(l.ErrorClass)
			}
			if l.TableRow != "" {
				rows.add(l.TableRow)
			}
			if l.Rule != "" {
				rules.add(l.Rule)
			}
			switch l.Affinity {
			case "new":
				r.Routing.Conversations++
			case "kept":
				r.Routing.Kept++
			case "moved":
				r.Routing.Moved++
			}
			if len(l.FellBackFrom) > 0 {
				r.Routing.FellBack++
			}
			if l.Where != "" {
				if ttfb[w] == nil {
					ttfb[w], total[w] = &Histogram{}, &Histogram{}
				}
				if l.FirstByteMS != nil {
					ttfb[w].Add(*l.FirstByteMS)
				}
				total[w].Add(l.TotalMS)
			}
			r.price(&l, o.Config, ref, costs, unpriced)
		}
	}
	r.ByWhere, r.ByTeam, r.ByRepo, r.ByTask, r.ByTarget = where.list(), team.list(), repo.list(), task.list(), target.list()
	r.Errors, r.TableRows, r.Rules = errs.list(), rows.list(), rules.list()
	for _, g := range r.ByWhere {
		h, ok := total[g.Name]
		if !ok {
			continue
		}
		f := ttfb[g.Name]
		r.Latency = append(r.Latency, Latency{Where: g.Name, Requests: g.Requests,
			FirstByteP50: f.Percentile(.5), FirstByteP95: f.Percentile(.95), TotalP50: h.Percentile(.5), TotalP95: h.Percentile(.95)})
	}
	for _, c := range costs {
		r.Costs = append(r.Costs, *c)
		r.Spend += c.Spend
		r.AtReference += c.Reference
		r.PricedRequests += c.Requests
	}
	slices.SortFunc(r.Costs, func(a, b Cost) int {
		if a.Spend != b.Spend {
			if a.Spend > b.Spend {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Target, b.Target)
	})
	for t, n := range unpriced {
		r.Unpriced = append(r.Unpriced, Unpriced{t, n})
	}
	slices.SortFunc(r.Unpriced, func(a, b Unpriced) int { return strings.Compare(a.Target, b.Target) })
	if refName != "" {
		r.Saved = r.AtReference - r.Spend
		r.ReferenceNote = "the reference cost prices the same token counts at the reference model's prices; it is an estimate, " +
			"because models count tokens differently. Cached input tokens are priced at the full input price."
	}
	return r, nil
}

// price adds a record's spend, and its cost at the reference, when its
// backend and model have a price; otherwise it counts it as unpriced.
func (r *Report) price(l *line, cfg *config.Config, ref *config.Price, costs map[string]*Cost, unpriced map[string]int64) {
	if l.Backend == "" || l.TokensIn+l.TokensOut == 0 {
		return
	}
	name := l.Backend + "/" + l.Model
	var p config.Price
	ok := false
	if cfg != nil {
		if b, found := cfg.Backend(l.Backend); found {
			p, ok = b.PriceOf(l.Model)
		}
	}
	if !ok {
		if _, seen := unpriced[name]; seen || len(unpriced) < MaxGroups {
			unpriced[name]++
		}
		return
	}
	c := costs[name]
	if c == nil {
		if len(costs) >= MaxGroups {
			name = Other
			if c = costs[name]; c == nil {
				c = &Cost{Target: name}
				costs[name] = c
			}
		} else {
			c = &Cost{Target: name}
			costs[name] = c
		}
	}
	c.Requests++
	c.Spend += cost(p, l)
	if ref != nil {
		c.Reference += cost(*ref, l)
	}
}

func cost(p config.Price, l *line) float64 {
	return (float64(l.TokensIn)*p.InputPerMTok + float64(l.TokensOut)*p.OutputPerMTok) / 1e6
}

// reference resolves the reference model: the one asked for, or the
// frontier model with the highest output price.
func reference(o Options) (*config.Price, string, error) {
	if o.Config == nil {
		if o.Reference != "" {
			return nil, "", fmt.Errorf("%w: %s (no config to read prices from)", ErrNoReference, o.Reference)
		}
		return nil, "", nil
	}
	if o.Reference != "" {
		id, model, _ := strings.Cut(o.Reference, "/")
		b, ok := o.Config.Backend(id)
		if !ok || !b.Serves(model) {
			return nil, "", fmt.Errorf("--reference %s: no such backend and model in the config", o.Reference)
		}
		p, ok := b.Prices[model]
		if !ok {
			return nil, "", fmt.Errorf("%w: %s", ErrNoReference, o.Reference)
		}
		return &p, o.Reference, nil
	}
	var best *config.Price
	name := ""
	for _, b := range o.Config.Backends {
		if b.Where != config.WhereFrontier {
			continue
		}
		for _, m := range b.Models {
			p, ok := b.Prices[m]
			if ok && (best == nil || p.OutputPerMTok > best.OutputPerMTok) {
				best, name = &p, b.ID+"/"+m
			}
		}
	}
	return best, name, nil
}

func orNone(s, none string) string {
	if s == "" {
		return none
	}
	return s
}

func taskName(task, source string) string {
	if task == "" {
		return "unknown"
	}
	if source == "" {
		return task
	}
	return task + " (" + source + ")"
}

var errLongLine = errors.New("line too long")

// readLine reads one line without its newline, in bounded memory; a line
// over MaxLine is skipped and reported as errLongLine.
func readLine(br *bufio.Reader) ([]byte, error) {
	var out []byte
	for {
		b, err := br.ReadSlice('\n')
		if len(out)+len(b) > MaxLine {
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = br.ReadSlice('\n')
			}
			return nil, errLongLine
		}
		out = append(out, b...)
		switch {
		case err == nil:
			return bytes.TrimSuffix(out, []byte("\n")), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err == io.EOF && len(out) > 0:
			return out, nil
		default:
			return nil, err
		}
	}
}
