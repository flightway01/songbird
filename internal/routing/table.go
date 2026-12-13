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

// TableVersion is the only routing-table schema version understood.
const TableVersion = 1

// Table maps (repo, task) to a target with its evidence. Phase 3 produces
// it; until then a converted prototype table can be loaded.
type Table struct {
	Version   int         `json:"version"`
	Generated time.Time   `json:"generated"`
	Source    string      `json:"source"`
	Cells     []TableCell `json:"cells"`

	index map[[2]string]TableCell
}

// TableCell is one entry.
type TableCell struct {
	Repo     string        `json:"repo"`
	Task     string        `json:"task"`
	Target   config.Target `json:"target"`
	Evidence string        `json:"evidence"`
}

func (t *Table) lookup(repo, task string) (TableCell, bool) {
	c, ok := t.index[[2]string{repo, task}]
	return c, ok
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
	if t.Version != TableVersion {
		add("version", "must be %d, got %d", TableVersion, t.Version)
	}
	if t.Generated.IsZero() {
		add("generated", "required (RFC 3339 time)")
	}
	t.index = map[[2]string]TableCell{}
	for i, c := range t.Cells {
		p := fmt.Sprintf("cells[%d]", i)
		if strings.TrimSpace(c.Repo) == "" {
			add(p+".repo", "required")
		}
		if !slices.Contains(config.Tasks, c.Task) {
			add(p+".task", "must be build, verify or research, got %q", c.Task)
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
