package score

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/flightway01/songbird/internal/evals/config"
)

// Table is the gateway's routing table, schema version 1
// (internal/routing.ParseTable reads it).
type Table struct {
	Version   int         `json:"version"`
	Generated time.Time   `json:"generated"`
	Source    string      `json:"source"`
	Cells     []TableCell `json:"cells"`
}

// TableCell is one repo × kind decision.
type TableCell struct {
	Repo     string `json:"repo"`
	Task     string `json:"task"`
	Target   Target `json:"target"`
	Evidence string `json:"evidence"`
}

// Target names a gateway backend and one of its models.
type Target struct {
	Backend string `json:"backend"`
	Model   string `json:"model"`
}

// Decision explains one cell, for people.
type Decision struct {
	TableCell
	Model string // the chosen eval model, or "" for the frontier
}

// TooFew says plainly that a cell ran fewer tasks than the bar needs.
func TooFew(run, need int) string {
	return fmt.Sprintf("%d tasks, the bar needs %d", run, need)
}

// Check says whether a cell clears every bar, and if not, why not.
func Check(c Cell, cfg *config.Config) (ok bool, why []string) {
	b := cfg.Bars
	budget := cfg.TimeBudget[c.Kind].D()
	if c.Passed == 0 {
		why = append(why, "passed none")
	}
	if c.Run < b.MinTasks {
		why = append(why, TooFew(c.Run, b.MinTasks))
	}
	if c.Rate < b.PassRate {
		why = append(why, fmt.Sprintf("pass rate %.0f%% below %.0f%%", 100*c.Rate, 100*b.PassRate))
	}
	if c.Low < b.LowerBound {
		why = append(why, fmt.Sprintf("interval low end %.0f%% below %.0f%%", 100*c.Low, 100*b.LowerBound))
	}
	if c.Median > budget {
		why = append(why, fmt.Sprintf("median %s over the %s budget", secs(c.Median), secs(budget)))
	}
	return len(why) == 0, why
}

// Build decides every repo × kind: the first local model in preference
// order that clears every bar, otherwise the frontier model. A model that
// passed nothing is never chosen.
func Build(cfg *config.Config, cells []Cell, now time.Time) (Table, []Decision) {
	byKey := map[[3]string]Cell{}
	for _, c := range cells {
		byKey[[3]string{c.Repo, c.Kind, c.Model}] = c
	}
	t := Table{Version: 1, Generated: now.UTC(), Source: "songbird eval table (tuning set)"}
	var ds []Decision
	for _, r := range cfg.Repos {
		for _, kind := range config.Kinds {
			d := Decision{TableCell: TableCell{Repo: r.Name, Task: kind,
				Target: Target{cfg.Frontier.Backend, cfg.Frontier.Model}}}
			var best *Cell
			var bestWhy []string
			for _, m := range cfg.Models {
				if m.Where == "frontier" {
					continue
				}
				c, ok := byKey[[3]string{r.Name, kind, m.Name}]
				if !ok {
					continue
				}
				pass, why := Check(c, cfg)
				if pass && c.Passed > 0 {
					d.Model = m.Name
					d.Target = Target{m.Target.Backend, m.Target.Model}
					d.Evidence = fmt.Sprintf("%s passed %d of %d %s tasks (median %s, 95%% interval %.0f-%.0f%%); bar %.0f%%",
						m.Name, c.Passed, c.Run, kind, secs(c.Median), 100*c.Low, 100*c.High, 100*cfg.Bars.PassRate)
					break
				}
				if best == nil || c.Rate > best.Rate || (c.Rate == best.Rate && c.Passed > best.Passed) {
					cc := c
					best, bestWhy = &cc, why
				}
			}
			if d.Model == "" {
				if best == nil {
					d.Evidence = fmt.Sprintf("no local model was scored on %s tasks; using the frontier model", kind)
				} else {
					d.Evidence = fmt.Sprintf("no local model passed: best was %s at %d of %d %s tasks (%s); using the frontier model",
						best.Model, best.Passed, best.Run, kind, strings.Join(bestWhy, "; "))
				}
			}
			t.Cells = append(t.Cells, d.TableCell)
			ds = append(ds, d)
		}
	}
	return t, ds
}

// JSON encodes the table.
func (t Table) JSON() []byte {
	b, _ := json.MarshalIndent(t, "", "  ")
	return append(b, '\n')
}
