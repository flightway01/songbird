// Package tasks builds verified eval tasks from a repository, grades a
// model's answer to one by running the repository's own tests in a sandbox,
// and runs a model over a task set.
//
// Build and verify tasks are graded by execution. Research tasks are
// multiple-choice questions whose answer is computed from the syntax tree;
// they are a proxy for understanding a codebase, not a measure of it.
package tasks

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/flightway01/songbird/internal/evals/lang"
	"github.com/flightway01/songbird/internal/evals/lang/golang"
	"github.com/flightway01/songbird/internal/evals/lang/node"
)

// Sets.
const (
	SetTuning = "tuning"
	SetHeld   = "held"
)

// Task is one checkable task.
type Task struct {
	ID     string `json:"id"`
	Repo   string `json:"repo"`
	Commit string `json:"commit"`
	Tree   string `json:"tree"`
	Lang   string `json:"lang"`
	Kind   string `json:"kind"`
	Set    string `json:"set"`
	Seed   int64  `json:"seed"`
	// Prompt is the whole user message. It holds the company's code and
	// stays in the data directory.
	Prompt string `json:"prompt"`

	// Build and verify.
	Unit     lang.Unit `json:"unit,omitzero"`
	Mutation string    `json:"mutation,omitempty"`
	// Base is the file the grader splices the answer into: the stubbed file
	// for build, the mutated file for verify.
	Base string `json:"base,omitempty"`
	// Original is the function as committed, for the grader's baselines.
	Original string `json:"original,omitempty"`

	// Research.
	Question string   `json:"question,omitempty"` // caller, callee or implements
	Choices  []string `json:"choices,omitempty"`
	Answer   string   `json:"answer,omitempty"` // a letter
	// LoopPrompt is the research question for loop mode: no code in it.
	// Empty when the question was dropped from loop mode (see OneSearch).
	LoopPrompt string `json:"loop_prompt,omitempty"`
	// OneSearch marks a research question one search can answer: some
	// line in the repo names both the subject and the right option, and
	// none names the subject and a wrong one. Such questions are kept for
	// one-shot mode and dropped from loop mode.
	OneSearch bool `json:"one_search,omitempty"`
}

// TaskID derives a task id from what the task is made of.
func TaskID(kind string, src Source, repo, key string, seed int64) string {
	h := sha256.Sum256([]byte(strings.Join([]string{kind, repo, src.Commit, src.Tree, key, fmt.Sprint(seed)}, "\x00")))
	return kind + "-" + hex.EncodeToString(h[:6])
}

// SetFor puts a task in the tuning or held-back set, by its id and the seed.
func SetFor(id string, seed int64, heldPercent int) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s\x00split\x00%d", id, seed)))
	if int(binary.BigEndian.Uint64(h[:8])%100) < heldPercent {
		return SetHeld
	}
	return SetTuning
}

// Adapter returns the adapter for a language name.
func Adapter(name string) (lang.Adapter, error) {
	switch name {
	case "go":
		return golang.New(), nil
	case "node":
		return node.New(), nil
	}
	return nil, fmt.Errorf("no adapter for language %q", name)
}

// Manifest describes one build of a repo's tasks.
type Manifest struct {
	Repo    string         `json:"repo"`
	Lang    string         `json:"lang"`
	Source  Source         `json:"source"`
	Seed    int64          `json:"seed"`
	Built   time.Time      `json:"built"`
	Sandbox string         `json:"sandbox"`
	Units   int            `json:"units_found"`
	Tried   int            `json:"units_tried"`
	Kept    map[string]int `json:"kept"`
	Skipped map[string]int `json:"skipped"`
}

// Layout is where state lives under the data directory.
type Layout struct{ Dir string }

// RepoDir is one build's directory.
func (l Layout) RepoDir(repo, tree string) string { return filepath.Join(l.Dir, "repos", repo, tree) }

// Snapshot is the committed tree, extracted.
func (l Layout) Snapshot(repo, tree string) string {
	return filepath.Join(l.RepoDir(repo, tree), "snapshot")
}

// WarmCache is the build cache filled only by runs of the repo's own code.
func (l Layout) WarmCache(repo, tree string) string {
	return filepath.Join(l.RepoDir(repo, tree), "cache")
}

func (l Layout) current(repo string) string { return filepath.Join(l.Dir, "repos", repo, "current") }

// Work is where throwaway workspaces are made.
func (l Layout) Work() string { return filepath.Join(l.Dir, "work") }

// Results is the results file for one model.
func (l Layout) Results(model string) string {
	return filepath.Join(l.Dir, "results", model+".jsonl")
}

// SaveTasks writes a build: its tasks and manifest, then marks it current.
func (l Layout) SaveTasks(m Manifest, ts []Task) error {
	dir := l.RepoDir(m.Repo, m.Source.Tree)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := writeJSONL(filepath.Join(dir, "tasks.jsonl"), ts); err != nil {
		return err
	}
	mb, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), append(mb, '\n'), 0o600); err != nil {
		return err
	}
	return os.WriteFile(l.current(m.Repo), []byte(m.Source.Tree+"\n"), 0o600)
}

// LoadTasks reads the current build of repo.
func (l Layout) LoadTasks(repo string) (Manifest, []Task, error) {
	b, err := os.ReadFile(l.current(repo))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Manifest{}, nil, fmt.Errorf("no tasks built for repo %q yet (run: songbird eval build)", repo)
		}
		return Manifest{}, nil, err
	}
	dir := l.RepoDir(repo, strings.TrimSpace(string(b)))
	var m Manifest
	mb, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return m, nil, err
	}
	if err := json.Unmarshal(mb, &m); err != nil {
		return m, nil, err
	}
	ts, err := readJSONL[Task](filepath.Join(dir, "tasks.jsonl"))
	return m, ts, err
}

func writeJSONL[T any](path string, items []T) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	for _, it := range items {
		if err := enc.Encode(it); err != nil {
			f.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readJSONL[T any](path string) ([]T, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []T
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for sc.Scan() {
		if len(strings.TrimSpace(sc.Text())) == 0 {
			continue
		}
		var v T
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		out = append(out, v)
	}
	return out, sc.Err()
}

// workspace makes a throwaway copy of the snapshot. cache, when set, is
// cloned in as the private build cache. The caller must call cleanup.
func (l Layout) workspace(snapshot, cache string, wantCache bool) (lang.Workspace, func(), error) {
	if !filepath.IsAbs(l.Dir) {
		return lang.Workspace{}, nil, fmt.Errorf("data directory %q is not an absolute path", l.Dir)
	}
	if err := os.MkdirAll(l.Work(), 0o700); err != nil {
		return lang.Workspace{}, nil, err
	}
	var rb [8]byte
	_, _ = rand.Read(rb[:])
	root := filepath.Join(l.Work(), hex.EncodeToString(rb[:]))
	if err := os.Mkdir(root, 0o700); err != nil {
		return lang.Workspace{}, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(root) }
	ws := lang.Workspace{Root: root, Repo: filepath.Join(root, "repo"), Tmp: filepath.Join(root, "tmp")}
	if err := CloneTree(snapshot, ws.Repo); err != nil {
		cleanup()
		return ws, nil, err
	}
	if err := os.Mkdir(ws.Tmp, 0o700); err != nil {
		cleanup()
		return ws, nil, err
	}
	if wantCache {
		ws.Cache = filepath.Join(root, "cache")
		var err error
		if _, statErr := os.Stat(cache); cache != "" && statErr == nil {
			err = CloneTree(cache, ws.Cache)
		} else {
			err = os.Mkdir(ws.Cache, 0o700)
		}
		if err != nil {
			cleanup()
			return ws, nil, err
		}
	}
	return ws, cleanup, nil
}
