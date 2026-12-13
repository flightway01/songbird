package routing

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/flightway01/songbird/internal/config"
)

// TableVersion is the newest routing-table schema version. Version 1 has
// only exact (repo, task) cells; version 2 adds wildcard rows, where "*"
// stands for any repo or any task.
const TableVersion = 2

// Any is the wildcard in a version 2 row.
const Any = "*"

// Which kind of row answered a lookup. The route record carries these words.
const (
	RowExact       = "exact"
	RowRepoAnyTask = "repo_any_task"
	RowAnyRepoTask = "any_repo_task"
	RowAnyAny      = "any_any"
)

// rowWords says in plain words which kind of row answered, for the reason.
var rowWords = map[string]string{
	RowExact:       "the row for this repo and task",
	RowRepoAnyTask: "the row for this repo and any task",
	RowAnyRepoTask: "the row for this task pooled across repos",
	RowAnyAny:      "the row for any repo and any task",
}

// Table maps (repo, task) to a target with its evidence. Phase 3 produces
// it; until then a converted prototype table can be loaded.
type Table struct {
	Version   int         `json:"version"`
	Generated time.Time   `json:"generated"`
	Source    string      `json:"source"`
	Cells     []TableCell `json:"cells"`

	index map[[2]string]TableCell
	repos map[string]bool // repos with at least one row of their own
}

// TableCell is one entry.
type TableCell struct {
	Repo     string        `json:"repo"`
	Task     string        `json:"task"`
	Target   config.Target `json:"target"`
	Evidence string        `json:"evidence"`
}

// lookup finds the row for a request, most specific first:
//
//  1. exact (repo, task);
//  2. with a task: ("*", task), when the repo is unknown, missing, or has
//     no row for that task;
//  3. with no task and a known repo: (repo, "*");
//  4. ("*", "*").
//
// A repo is known when the table has a row of its own for it. The second
// result names the kind of row; "" means no row.
func (t *Table) lookup(repo, task string) (TableCell, string) {
	get := func(r, k string) (TableCell, bool) {
		c, ok := t.index[[2]string{r, k}]
		return c, ok
	}
	known := repo != "" && t.repos[repo]
	if known && task != "" {
		if c, ok := get(repo, task); ok {
			return c, RowExact
		}
	}
	if task != "" {
		if c, ok := get(Any, task); ok {
			return c, RowAnyRepoTask
		}
	}
	if known && task == "" {
		if c, ok := get(repo, Any); ok {
			return c, RowRepoAnyTask
		}
	}
	if c, ok := get(Any, Any); ok {
		return c, RowAnyAny
	}
	return TableCell{}, ""
}

// LoadTable reads and validates a table file against cfg. An empty path
// means no table. Every problem is reported at once, with its field path.
func LoadTable(path string, cfg *config.Config) (*Table, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read routing table: %w", err)
	}
	return ParseTable(data, cfg)
}

// ParseTable decodes strictly (unknown fields are errors) and validates.
func ParseTable(data []byte, cfg *config.Config) (*Table, error) {
	var t Table
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return nil, fmt.Errorf("routing table: %w", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("routing table: trailing data after the JSON object")
	}
	var errs config.Errors
	add := func(path, format string, args ...any) {
		errs = append(errs, config.FieldError{Path: path, Message: fmt.Sprintf(format, args...)})
	}
	if t.Version != 1 && t.Version != 2 {
		add("version", "must be 1 or 2, got %d", t.Version)
	}
	if t.Generated.IsZero() {
		add("generated", "required (RFC 3339 time)")
	}
	t.index = map[[2]string]TableCell{}
	t.repos = map[string]bool{}
	wild := t.Version >= 2
	for i, c := range t.Cells {
		p := fmt.Sprintf("cells[%d]", i)
		switch {
		case strings.TrimSpace(c.Repo) == "":
			add(p+".repo", "required")
		case c.Repo == Any && !wild:
			add(p+".repo", `"*" needs table version 2`)
		case c.Repo != Any && strings.Contains(c.Repo, Any):
			add(p+".repo", `"*" stands alone, never inside a name`)
		case c.Repo != Any:
			t.repos[c.Repo] = true
		}
		switch {
		case c.Task == Any && wild:
		case c.Task == Any:
			add(p+".task", `"*" needs table version 2`)
		case !slices.Contains(config.Tasks, c.Task):
			add(p+".task", "must be build, verify, research or *, got %q", c.Task)
		}
		b, ok := cfg.Backend(c.Target.Backend)
		switch {
		case !ok:
			add(p+".target.backend", "no backend with id %q", c.Target.Backend)
		case !b.Serves(c.Target.Model):
			add(p+".target.model", "backend %q does not list model %q", c.Target.Backend, c.Target.Model)
		}
		if strings.TrimSpace(c.Evidence) == "" {
			add(p+".evidence", "required: say why this target was chosen")
		}
		k := [2]string{c.Repo, c.Task}
		if _, dup := t.index[k]; dup {
			add(p, "duplicate cell for repo %q task %q", c.Repo, c.Task)
		}
		t.index[k] = c
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("routing table:\n%w", errs)
	}
	return &t, nil
}
