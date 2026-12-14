// Package config loads and validates the gateway's single YAML file.
//
// Loading is strict: unknown keys, wrong types and duplicate keys are errors.
// Validation reports every problem at once, each with its field path. The file
// never holds a secret, only the name of an environment variable or file that
// does.
//
// Relative paths in the file (data_dir, log.route_record, the TLS files,
// credential_file, routing.table_file) are resolved against the directory of
// the config file, so the gateway behaves the same whatever directory it is
// started from.
//
// Environment overrides, applied after the file is read and before validation:
//
//	SONGBIRD_CONFIG    path of the config file, when --config is not given
//	SONGBIRD_LISTEN    replaces server.listen
//	SONGBIRD_DATA_DIR  replaces data_dir (relative to the working directory)
package config

import (
	"path/filepath"
	"time"
)

// Environment variable names for the documented overrides.
const (
	EnvConfig  = "SONGBIRD_CONFIG"
	EnvListen  = "SONGBIRD_LISTEN"
	EnvDataDir = "SONGBIRD_DATA_DIR"
)

// DefaultPath is used when neither --config nor SONGBIRD_CONFIG is given.
const DefaultPath = "songbird.yaml"

// Backend kinds.
const (
	KindOpenAI    = "openai"
	KindAnthropic = "anthropic"
)

// Where a backend runs.
const (
	// WhereOwn is an open-weight model on a model server the company runs on
	// its own hardware. Optional.
	WhereOwn = "own"
	// WhereHosted is an open-weight model served for the company remotely,
	// by a hosting provider or on compute it rents.
	WhereHosted = "hosted"
	// WhereFrontier is a frontier model reached over its provider's API.
	WhereFrontier = "frontier"
)

// DefaultAnthropicVersion is sent to anthropic backends when neither the
// client nor the config names a version.
const DefaultAnthropicVersion = "2026-10-21"

// Fallback policies for a rule.
const (
	FallbackNone        = "none"
	FallbackUnavailable = "unavailable"
)

// Task hints a rule may match on.
var Tasks = []string{"build", "verify", "research"}

// Config is the whole file.
type Config struct {
	Server   Server    `yaml:"server"`
	DataDir  string    `yaml:"data_dir"`
	Log      Log       `yaml:"log"`
	Limits   Limits    `yaml:"limits"`
	Timeouts Timeouts  `yaml:"timeouts"`
	Backends []Backend `yaml:"backends"`
	Routing  Routing   `yaml:"routing"`
	// Repos names the repos the gateway can recognise in a request when no
	// header names one. See docs/routing.md.
	Repos []Repo `yaml:"repos"`
	// Classify works out a request's task kind when no header gives it.
	Classify Classify `yaml:"classify"`
}

// Repo is one repo the gateway can recognise.
type Repo struct {
	// Name is the name the routing table, rules and keys use.
	Name string `yaml:"name"`
	// Paths are folder names or path suffixes ("payments-api",
	// "work/payments-api"); a request names the repo when one appears as
	// whole consecutive segments of an absolute path. Default: the name.
	Paths []string `yaml:"paths"`
	// Remotes are substrings of git remote URLs ("github.com/acme/payments").
	Remotes []string `yaml:"remotes"`
}

// Classify holds the task-kind rules.
type Classify struct {
	Rules []ClassifyRule `yaml:"rules"`
}

// ClassifyRule gives a task kind to requests matching every condition set
// in Match. Rules are tried in order; the first match wins.
type ClassifyRule struct {
	Name  string        `yaml:"name"`
	Task  string        `yaml:"task"`
	Match ClassifyMatch `yaml:"match"`
}

// ClassifyMatch holds a classify rule's conditions; an empty one holds.
type ClassifyMatch struct {
	// Model is an exact name or anchored '*' pattern on the model asked for.
	Model string `yaml:"model"`
	// ToolsAny: at least one of these tool names is offered.
	ToolsAny []string `yaml:"tools_any"`
	// ToolsAll: every one of these is offered.
	ToolsAll []string `yaml:"tools_all"`
	// ToolsNone: none of these is offered.
	ToolsNone []string `yaml:"tools_none"`
	// HasTools: the request offers tools (true) or none (false).
	HasTools *bool `yaml:"has_tools"`
	// SystemContains: the system prompt contains any of these.
	SystemContains []string `yaml:"system_contains"`
	// UserAgent is an exact value or anchored '*' pattern.
	UserAgent string `yaml:"user_agent"`
}

// Affinity keeps a conversation on the model that answered its first
// routed request.
type Affinity struct {
	Enabled          bool     `yaml:"enabled"`
	TTL              Duration `yaml:"ttl"`
	MaxConversations int      `yaml:"max_conversations"`
	// SessionHeaders are request headers that carry a client's session id,
	// tried in order.
	SessionHeaders []string `yaml:"session_headers"`
}

// DefaultSessionHeaders are the session headers tried when none are set.
var DefaultSessionHeaders = []string{"x-claude-code-session-id", "x-session-id"}

// Server is the listener.
type Server struct {
	Listen         string   `yaml:"listen"`
	TLS            TLS      `yaml:"tls"`
	BehindTLSProxy bool     `yaml:"behind_tls_proxy"`
	ShutdownGrace  Duration `yaml:"shutdown_grace"`
}

// TLS names the certificate and key files. Both empty means plain HTTP.
type TLS struct {
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

// Enabled reports whether TLS is configured.
func (t TLS) Enabled() bool { return t.CertFile != "" || t.KeyFile != "" }

// Log configures the process log and the route record.
type Log struct {
	Level       string `yaml:"level"`
	Format      string `yaml:"format"`
	RouteRecord string `yaml:"route_record"`
	// OnRecordFailure is what happens while the route record cannot be
	// written: "refuse" (default) answers new requests 503 and reports not
	// ready; "continue" serves them unrecorded and logs how many.
	OnRecordFailure string `yaml:"on_record_failure"`
	// Audit is the audit log of admin actions; empty means audit.jsonl in
	// the data directory.
	Audit string `yaml:"audit"`
}

// AuditFile is the default audit log name inside the data directory.
const AuditFile = "audit.jsonl"

// AuditPath is where the audit log is: log.audit, or audit.jsonl in the
// data directory.
func (c *Config) AuditPath() string {
	if c.Log.Audit != "" {
		return c.Log.Audit
	}
	return filepath.Join(c.DataDir, AuditFile)
}

// What to do when the route record cannot be written.
const (
	RecordRefuse   = "refuse"
	RecordContinue = "continue"
)

// Limits are per-request and per-key limits.
type Limits struct {
	MaxBodyBytes            int64    `yaml:"max_body_bytes"`
	MaxConcurrentPerKey     int      `yaml:"max_concurrent_per_key"`
	RequestsPerMinutePerKey int      `yaml:"requests_per_minute_per_key"`
	KeyCacheTTL             Duration `yaml:"key_cache_ttl"`
	// MaxResponseBytes caps a non-streamed backend response.
	MaxResponseBytes int64 `yaml:"max_response_bytes"`
	// BackendFailures consecutive availability failures rest a backend for
	// BackendCooldown.
	BackendFailures int      `yaml:"backend_failures"`
	BackendCooldown Duration `yaml:"backend_cooldown"`
	// AuthFailuresPerMinute is a token bucket per remote address for failed
	// authentication: an address may fail this many times in a burst, refilled
	// at this rate per minute. While its bucket is empty every request from
	// it gets 429. 0 turns the throttle off. The address is the connection's
	// own; forwarded-for headers are not trusted.
	AuthFailuresPerMinute int `yaml:"auth_failures_per_minute"`
}

// Timeouts apply to backend calls and to the whole request.
type Timeouts struct {
	Connect    Duration `yaml:"connect"`
	FirstByte  Duration `yaml:"first_byte"`
	StreamIdle Duration `yaml:"stream_idle"`
	Total      Duration `yaml:"total"`
}

// Backend is one upstream model service.
type Backend struct {
	ID             string   `yaml:"id"`
	Kind           string   `yaml:"kind"`
	BaseURL        string   `yaml:"base_url"`
	Where          string   `yaml:"where"`
	Models         []string `yaml:"models"`
	CredentialEnv  string   `yaml:"credential_env"`
	CredentialFile string   `yaml:"credential_file"`
	AllowInsecure  bool     `yaml:"allow_insecure"`
	// AnthropicVersion is sent as anthropic-version to an anthropic backend
	// when the client sent none. Only valid on anthropic backends.
	AnthropicVersion string `yaml:"anthropic_version"`
	// ImageURLs says whether requests carrying image URLs (which the backend
	// would fetch) may go to this backend: "allow" or "refuse". Inline image
	// data is always allowed. Default refuse for where: own and hosted, so
	// a client cannot make a machine inside the network fetch an address;
	// allow for frontier.
	ImageURLs string `yaml:"image_urls"`

	// Translation settings, used only when a client speaks the other
	// protocol. On anthropic backends:
	//
	// DefaultMaxTokens is the output limit sent when an OpenAI-style client
	// set none (the Anthropic protocol requires one).
	DefaultMaxTokens int64 `yaml:"default_max_tokens"`
	// Sampling is "drop" (default) to drop and list temperature and top_p,
	// which current API versions reject, or "keep" to send them.
	Sampling string `yaml:"sampling"`
	//
	// On openai backends:
	//
	// MaxTokensField names the output-limit field: "max_tokens" (default)
	// or "max_completion_tokens".
	MaxTokensField string `yaml:"max_tokens_field"`
	// StreamUsage asks for a final usage chunk on translated streams
	// (stream_options.include_usage). Default true.
	StreamUsage *bool `yaml:"stream_usage"`
	// ReasoningEffort is "send" to pass an Anthropic-style client's effort
	// as reasoning_effort, or "drop" to drop and list it. Some local servers
	// refuse reasoning_effort for models that do not reason, so the default
	// is drop for where: own and send otherwise.
	ReasoningEffort string `yaml:"reasoning_effort"`

	// Prices, per model this backend lists, in currency per million tokens.
	// Optional: eval compare uses them to cost each arm. A model with no
	// price costs 0 on an own backend and is reported as unpriced otherwise.
	Prices map[string]Price `yaml:"prices"`
}

// Price is what a model costs per million input and output tokens.
type Price struct {
	InputPerMTok  float64 `yaml:"input_per_mtok"`
	OutputPerMTok float64 `yaml:"output_per_mtok"`
}

// PriceOf returns the model's price and whether one is known: listed, or
// an own backend's model (own hardware defaults to 0).
func (b Backend) PriceOf(model string) (Price, bool) {
	if p, ok := b.Prices[model]; ok {
		return p, true
	}
	return Price{}, b.Where == WhereOwn
}

// Translation defaults.
const (
	DefaultMaxTokens   = 16000
	SamplingDrop       = "drop"
	SamplingKeep       = "keep"
	MaxTokensField     = "max_tokens"
	MaxCompletionField = "max_completion_tokens"
	ImageURLsAllow     = "allow"
	ImageURLsRefuse    = "refuse"
	EffortSend         = "send"
	EffortDrop         = "drop"
)

// MaxKeyCacheTTL caps limits.key_cache_ttl: a revoked key must stop working
// within a minute.
const MaxKeyCacheTTL = Duration(time.Minute)

// WantsStreamUsage reports whether translated streams ask for usage.
func (b Backend) WantsStreamUsage() bool { return b.StreamUsage == nil || *b.StreamUsage }

// Protocol returns the wire protocol of the backend: "openai" or
// "anthropic".
func (b Backend) Protocol() string { return b.Kind }

// HasCredential reports whether the backend names a credential source.
func (b Backend) HasCredential() bool { return b.CredentialEnv != "" || b.CredentialFile != "" }

// Serves reports whether the backend lists model.
func (b Backend) Serves(model string) bool {
	for _, m := range b.Models {
		if m == model {
			return true
		}
	}
	return false
}

// Routing is the Phase 1 policy.
type Routing struct {
	AllowDirect bool     `yaml:"allow_direct"`
	Rules       []Rule   `yaml:"rules"`
	TableFile   string   `yaml:"table_file"`
	Affinity    Affinity `yaml:"affinity"`
}

// Rule is one policy rule, tried in order.
type Rule struct {
	Name     string   `yaml:"name"`
	Match    Match    `yaml:"match"`
	Targets  []Target `yaml:"targets"`
	Fallback string   `yaml:"fallback"`
	Reason   string   `yaml:"reason"`
}

// Match holds a rule's conditions. An empty field matches anything.
type Match struct {
	Model string `yaml:"model"`
	Team  string `yaml:"team"`
	Repo  string `yaml:"repo"`
	Task  string `yaml:"task"`
}

// Target is a backend and one of its models.
type Target struct {
	Backend string `yaml:"backend"`
	Model   string `yaml:"model"`
}

// Backend returns the backend with id, if configured.
func (c *Config) Backend(id string) (Backend, bool) {
	for _, b := range c.Backends {
		if b.ID == id {
			return b, true
		}
	}
	return Backend{}, false
}

// Default returns a config holding every default value. Backends and rules
// are empty; a file must supply them.
func Default() *Config {
	return &Config{
		Server: Server{
			Listen:        "127.0.0.1:8080",
			ShutdownGrace: Duration(30 * time.Second),
		},
		DataDir: "./data",
		Log: Log{
			Level:           "info",
			Format:          "json",
			RouteRecord:     "stdout",
			OnRecordFailure: RecordRefuse,
		},
		Limits: Limits{
			MaxBodyBytes:            32 << 20,
			MaxConcurrentPerKey:     16,
			RequestsPerMinutePerKey: 600,
			KeyCacheTTL:             Duration(5 * time.Second),
			MaxResponseBytes:        64 << 20,
			BackendFailures:         3,
			BackendCooldown:         Duration(30 * time.Second),
			AuthFailuresPerMinute:   30,
		},
		Timeouts: Timeouts{
			Connect:    Duration(10 * time.Second),
			FirstByte:  Duration(120 * time.Second),
			StreamIdle: Duration(60 * time.Second),
			Total:      Duration(30 * time.Minute),
		},
		Routing: Routing{Affinity: Affinity{
			Enabled:          true,
			TTL:              Duration(30 * time.Minute),
			MaxConversations: 100000,
		}},
	}
}
