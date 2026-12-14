// Package config reads the evals config file. It is separate from the
// gateway's config: evals name repositories, models in order of preference,
// bars and time budgets, and sandbox settings.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	gwconfig "github.com/flightway01/songbird/internal/config"
	"go.yaml.in/yaml/v3"
)

// Kinds are the task kinds, in the gateway's vocabulary.
var Kinds = []string{"build", "verify", "research"}

// Modes: how a task is asked. oneshot puts the code in the prompt and takes
// one reply; loop gives the model tools over the task's tree and lets it
// work in steps, as a coding tool does. The two are never pooled.
const (
	ModeOneshot = "oneshot"
	ModeLoop    = "loop"
)

// Modes lists both.
var Modes = []string{ModeOneshot, ModeLoop}

// Config is the whole file.
type Config struct {
	DataDir string `yaml:"data_dir"`
	// Seed makes task choice and the tuning/held-back split reproducible.
	Seed int64 `yaml:"seed"`
	// HeldBackPercent of tasks go to the held-back set, which nothing tunes on.
	HeldBackPercent int        `yaml:"held_back_percent"`
	Repos           []Repo     `yaml:"repos"`
	Endpoints       []Endpoint `yaml:"endpoints"`
	// Models in order of preference: cheapest first.
	Models   []Model  `yaml:"models"`
	Frontier Frontier `yaml:"frontier"`
	Bars     Bars     `yaml:"bars"`
	// TimeBudget is the largest median model time a kind may have.
	TimeBudget map[string]gwconfig.Duration `yaml:"time_budget"`
	Run        Run                          `yaml:"run"`
	Sandbox    Sandbox                      `yaml:"sandbox"`
}

// Repo is one repository to build tasks from.
type Repo struct {
	// Name is what the gateway's x-songbird-repo hint carries.
	Name string `yaml:"name"`
	// Path is a directory inside a git work tree. Tasks come from the
	// committed tree at HEAD, never from uncommitted files.
	Path string `yaml:"path"`
	// Lang selects the adapter: go or node.
	Lang string `yaml:"lang"`
	// Exclude lists path prefixes (relative to Path) to leave out.
	Exclude []string `yaml:"exclude"`
	// MaxUnits caps how many units are tried per kind (chosen by seed).
	MaxUnits int `yaml:"max_units"`
	// MaxResearch caps research questions.
	MaxResearch int `yaml:"max_research"`
	// AllowLoopback lets this repo's tests use 127.0.0.1 in the sandbox
	// (tests that start a local server). It also lets model-written code
	// reach other services on this machine, so it is off by default.
	AllowLoopback bool `yaml:"allow_loopback"`
}

// Endpoint is an OpenAI-style service.
type Endpoint struct {
	ID      string `yaml:"id"`
	BaseURL string `yaml:"base_url"`
	// KeyEnv names the environment variable holding the key; empty for none.
	KeyEnv string `yaml:"key_env"`
}

// Model is one model to score.
type Model struct {
	// Name is the short name used in commands, scores and evidence.
	Name     string `yaml:"name"`
	Endpoint string `yaml:"endpoint"`
	// Call is the model name sent to the endpoint. Through the Songbird
	// gateway that is <backend>/<model>.
	Call string `yaml:"call"`
	// Target is the gateway backend and model the routing table names.
	// Defaults to Call split at its first "/".
	Target gwconfig.Target `yaml:"target"`
	// Where: own, hosted or frontier, as in the gateway's config. Only own
	// and hosted are routed to on evidence; the frontier model is the
	// fallback.
	Where string `yaml:"where"`
	// Extra fields merged into each request body (for example a reasoning
	// setting the server understands).
	Extra map[string]any `yaml:"extra"`
	// MaxTokens and Timeout override run.max_tokens and run.timeout for
	// this model (a model that reasons at length needs more of both).
	MaxTokens int               `yaml:"max_tokens"`
	Timeout   gwconfig.Duration `yaml:"timeout"`
	// Loop overrides run.loop for this model; zero fields inherit.
	Loop Loop `yaml:"loop"`
}

// Loop limits one loop-mode attempt.
type Loop struct {
	// MaxSteps is how many replies the model may give (each a set of tool
	// calls or the final answer).
	MaxSteps int `yaml:"max_steps"`
	// MaxTokens caps prompt and completion tokens over the whole loop.
	MaxTokens int `yaml:"max_tokens"`
	// MaxTime caps the wall time of the whole loop, tool runs included.
	MaxTime gwconfig.Duration `yaml:"max_time"`
}

// LoopFor returns a model's loop limits, its own values over run.loop.
func (c *Config) LoopFor(own Loop) Loop {
	l := c.Run.Loop
	if own.MaxSteps > 0 {
		l.MaxSteps = own.MaxSteps
	}
	if own.MaxTokens > 0 {
		l.MaxTokens = own.MaxTokens
	}
	if own.MaxTime > 0 {
		l.MaxTime = own.MaxTime
	}
	return l
}

// Frontier is the target a cell gets when no local model passed, and the
// other arm of eval compare.
type Frontier struct {
	Backend string `yaml:"backend"`
	Model   string `yaml:"model"`
	// Endpoint and Call say how eval compare reaches it: by default the
	// endpoint of the first model, as <backend>/<model>.
	Endpoint  string            `yaml:"endpoint"`
	Call      string            `yaml:"call"`
	MaxTokens int               `yaml:"max_tokens"`
	Timeout   gwconfig.Duration `yaml:"timeout"`
	Loop      Loop              `yaml:"loop"`
}

// Target is the gateway target the frontier names.
func (f Frontier) Target() gwconfig.Target {
	return gwconfig.Target{Backend: f.Backend, Model: f.Model}
}

// Limits returns the max tokens and timeout for a model, its own values
// over the run-wide ones.
func (c *Config) Limits(maxTokens int, timeout gwconfig.Duration) (int, gwconfig.Duration) {
	if maxTokens <= 0 {
		maxTokens = c.Run.MaxTokens
	}
	if timeout <= 0 {
		timeout = c.Run.Timeout
	}
	return maxTokens, timeout
}

// Bars decide whether a model passed a repo and kind.
type Bars struct {
	PassRate   float64 `yaml:"pass_rate"`
	LowerBound float64 `yaml:"lower_bound"`
	MinTasks   int     `yaml:"min_tasks"`
	// Mode is which mode's results decide a cell: loop (default) or oneshot.
	Mode string `yaml:"mode"`
}

// Run configures calling models.
type Run struct {
	Concurrency int               `yaml:"concurrency"`
	Timeout     gwconfig.Duration `yaml:"timeout"`
	MaxTokens   int               `yaml:"max_tokens"`
	Temperature float64           `yaml:"temperature"`
	// Loop limits each loop-mode attempt.
	Loop Loop `yaml:"loop"`
}

// Sandbox configures test runs.
type Sandbox struct {
	TestTimeout   gwconfig.Duration `yaml:"test_timeout"`
	OutputCap     int               `yaml:"output_cap"`
	Concurrency   int               `yaml:"concurrency"`
	AllowLoopback bool              `yaml:"allow_loopback"`
}

// Default returns every default value.
func Default() *Config {
	return &Config{
		DataDir:         "./songbird-evals",
		Seed:            1,
		HeldBackPercent: 30,
		Bars:            Bars{PassRate: 0.8, LowerBound: 0.6, MinTasks: 20, Mode: ModeLoop},
		TimeBudget: map[string]gwconfig.Duration{
			"build":    gwconfig.Duration(120 * time.Second),
			"verify":   gwconfig.Duration(120 * time.Second),
			"research": gwconfig.Duration(60 * time.Second),
		},
		Run: Run{Concurrency: 1, Timeout: gwconfig.Duration(180 * time.Second), MaxTokens: 2048,
			Loop: Loop{MaxSteps: 12, MaxTokens: 64000, MaxTime: gwconfig.Duration(10 * time.Minute)}},
		Sandbox: Sandbox{TestTimeout: gwconfig.Duration(120 * time.Second), OutputCap: 64 << 10,
			Concurrency: 4},
	}
}

// Load reads, resolves relative paths against the file's directory, and
// validates.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read evals config: %w", err)
	}
	c, err := Parse(data)
	if err != nil {
		return nil, err
	}
	// Relative paths resolve against the file's own directory, made
	// absolute: the sandbox needs absolute paths, and the command may run
	// from anywhere.
	base, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("evals config: %w", err)
	}
	abs := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(base, p)
	}
	c.DataDir = abs(c.DataDir)
	for i := range c.Repos {
		c.Repos[i].Path = abs(c.Repos[i].Path)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// Parse decodes strictly over the defaults.
func Parse(data []byte) (*Config, error) {
	c := Default()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("evals config: file is empty")
		}
		return nil, fmt.Errorf("evals config: %w", err)
	}
	for i := range c.Models {
		m := &c.Models[i]
		if m.Target.Backend == "" && m.Target.Model == "" {
			if b, mod, ok := strings.Cut(m.Call, "/"); ok {
				m.Target = gwconfig.Target{Backend: b, Model: mod}
			}
		}
	}
	return c, nil
}

// Validate reports every problem at once.
func (c *Config) Validate() error {
	var errs []string
	add := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }
	if c.DataDir == "" {
		add("data_dir: required")
	}
	if c.HeldBackPercent < 0 || c.HeldBackPercent > 90 {
		add("held_back_percent: must be 0 to 90")
	}
	seen := map[string]bool{}
	for i, r := range c.Repos {
		p := fmt.Sprintf("repos[%d]", i)
		if r.Name == "" || strings.ContainsAny(r.Name, "/\\ *") {
			add("%s.name: required, without slashes, spaces or * (the table's wildcard)", p)
		}
		if seen["repo:"+r.Name] {
			add("%s.name: duplicate %q", p, r.Name)
		}
		seen["repo:"+r.Name] = true
		if r.Path == "" {
			add("%s.path: required", p)
		}
		if r.Lang != "go" && r.Lang != "node" {
			add("%s.lang: must be go or node, got %q", p, r.Lang)
		}
	}
	for i, e := range c.Endpoints {
		if e.ID == "" || e.BaseURL == "" {
			add("endpoints[%d]: id and base_url are required", i)
		}
		seen["ep:"+e.ID] = true
	}
	for i, m := range c.Models {
		p := fmt.Sprintf("models[%d]", i)
		if m.Name == "" || strings.ContainsAny(m.Name, "/\\ ") {
			add("%s.name: required, without slashes or spaces", p)
		}
		if seen["model:"+m.Name] {
			add("%s.name: duplicate %q", p, m.Name)
		}
		seen["model:"+m.Name] = true
		if !seen["ep:"+m.Endpoint] {
			add("%s.endpoint: no endpoint with id %q", p, m.Endpoint)
		}
		if m.Call == "" {
			add("%s.call: required", p)
		}
		if m.Target.Backend == "" || m.Target.Model == "" {
			add("%s.target: backend and model required (or a call of the form backend/model)", p)
		}
		if m.MaxTokens < 0 || m.Timeout < 0 {
			add("%s: max_tokens and timeout must not be negative", p)
		}
		switch {
		case m.Where == "rented":
			add("%s.where: rented was renamed: use hosted", p)
		case !slices.Contains([]string{"own", "hosted", "frontier"}, m.Where):
			add("%s.where: must be own, hosted or frontier, got %q", p, m.Where)
		}
	}
	if c.Frontier.Backend == "" || c.Frontier.Model == "" {
		add("frontier: backend and model required; it is where a cell goes when no local model passed")
	}
	if c.Frontier.Endpoint != "" && !seen["ep:"+c.Frontier.Endpoint] {
		add("frontier.endpoint: no endpoint with id %q", c.Frontier.Endpoint)
	}
	if c.Frontier.MaxTokens < 0 || c.Frontier.Timeout < 0 {
		add("frontier: max_tokens and timeout must not be negative")
	}
	if c.Bars.PassRate <= 0 || c.Bars.PassRate > 1 || c.Bars.LowerBound < 0 || c.Bars.LowerBound > c.Bars.PassRate {
		add("bars: need 0 < pass_rate <= 1 and 0 <= lower_bound <= pass_rate")
	}
	if !slices.Contains(Modes, c.Bars.Mode) {
		add("bars.mode: must be loop or oneshot, got %q", c.Bars.Mode)
	}
	if c.Run.Loop.MaxSteps < 1 || c.Run.Loop.MaxTokens < 1 || c.Run.Loop.MaxTime <= 0 {
		add("run.loop: max_steps, max_tokens and max_time must be positive")
	}
	loops := []Loop{c.Frontier.Loop}
	for _, m := range c.Models {
		loops = append(loops, m.Loop)
	}
	for _, l := range loops {
		if l.MaxSteps < 0 || l.MaxTokens < 0 || l.MaxTime < 0 {
			add("loop limits must not be negative")
			break
		}
	}
	if c.Bars.MinTasks < 1 {
		add("bars.min_tasks: must be at least 1")
	}
	for _, k := range Kinds {
		if c.TimeBudget[k] <= 0 {
			add("time_budget.%s: required", k)
		}
	}
	for k := range c.TimeBudget {
		if !slices.Contains(Kinds, k) {
			add("time_budget.%s: unknown kind", k)
		}
	}
	if c.Run.Concurrency < 1 || c.Sandbox.Concurrency < 1 {
		add("run.concurrency and sandbox.concurrency: must be at least 1")
	}
	if c.Run.Timeout <= 0 || c.Sandbox.TestTimeout <= 0 {
		add("run.timeout and sandbox.test_timeout: must be positive")
	}
	if len(errs) > 0 {
		return fmt.Errorf("evals config:\n  %s", strings.Join(errs, "\n  "))
	}
	return nil
}

// Repo returns the repo with name.
func (c *Config) Repo(name string) (Repo, bool) {
	for _, r := range c.Repos {
		if r.Name == name {
			return r, true
		}
	}
	return Repo{}, false
}

// Model returns the model with name.
func (c *Config) Model(name string) (Model, bool) {
	for _, m := range c.Models {
		if m.Name == name {
			return m, true
		}
	}
	return Model{}, false
}

// Endpoint returns the endpoint with id.
func (c *Config) Endpoint(id string) (Endpoint, bool) {
	for _, e := range c.Endpoints {
		if e.ID == id {
			return e, true
		}
	}
	return Endpoint{}, false
}
