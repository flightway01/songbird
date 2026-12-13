package config

import (
	"fmt"
	"maps"
	"math"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

var (
	// A backend id is used in "<backend>/<model>" and in headers and logs,
	// so it is kept short and plain.
	backendIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	envNameRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	versionRe   = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._-]{0,63}$`)
	ruleNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// normalize fills values a file may leave out.
func (c *Config) normalize() {
	for i := range c.Backends {
		b := &c.Backends[i]
		if b.ImageURLs == "" {
			b.ImageURLs = ImageURLsRefuse
			if b.Where == WhereFrontier {
				b.ImageURLs = ImageURLsAllow
			}
		}
		switch b.Kind {
		case KindAnthropic:
			if b.AnthropicVersion == "" {
				b.AnthropicVersion = DefaultAnthropicVersion
			}
			if b.DefaultMaxTokens == 0 {
				b.DefaultMaxTokens = DefaultMaxTokens
			}
			if b.Sampling == "" {
				b.Sampling = SamplingDrop
			}
		case KindOpenAI, KindPool:
			if b.MaxTokensField == "" {
				b.MaxTokensField = MaxTokensField
			}
			if b.ReasoningEffort == "" {
				b.ReasoningEffort = EffortSend
				if b.Where == WhereOwn {
					b.ReasoningEffort = EffortDrop
				}
			}
		}
	}
	c.Pool.normalize()
	for i := range c.Repos {
		if len(c.Repos[i].Paths) == 0 && c.Repos[i].Name != "" {
			c.Repos[i].Paths = []string{c.Repos[i].Name}
		}
	}
	if c.Routing.Affinity.SessionHeaders == nil {
		c.Routing.Affinity.SessionHeaders = DefaultSessionHeaders
	}
	for i := range c.Routing.Rules {
		if c.Routing.Rules[i].Fallback == "" {
			c.Routing.Rules[i].Fallback = FallbackNone
		}
	}
}

// Validate checks the whole config and returns every problem found.
func (c *Config) Validate() Errors {
	var errs Errors
	add := func(path, format string, args ...any) {
		errs = append(errs, FieldError{Path: path, Message: fmt.Sprintf(format, args...)})
	}

	// server
	host, port, err := net.SplitHostPort(c.Server.Listen)
	if err != nil {
		add("server.listen", "must be host:port, got %q", c.Server.Listen)
	} else {
		if n, err := strconv.Atoi(port); err != nil || n < 0 || n > 65535 {
			add("server.listen", "port %q is not a number from 0 to 65535", port)
		}
		if !c.Server.TLS.Enabled() && !c.Server.BehindTLSProxy && !IsLoopbackHost(host) {
			add("server.listen", "%q is not a loopback address; set server.tls, or set server.behind_tls_proxy: true if a TLS-terminating proxy sits in front", c.Server.Listen)
		}
	}
	if c.Server.TLS.Enabled() {
		if c.Server.TLS.CertFile == "" {
			add("server.tls.cert_file", "required when server.tls.key_file is set")
		}
		if c.Server.TLS.KeyFile == "" {
			add("server.tls.key_file", "required when server.tls.cert_file is set")
		}
	}
	if c.Server.ShutdownGrace < 0 {
		add("server.shutdown_grace", "must not be negative")
	}

	if strings.TrimSpace(c.DataDir) == "" {
		add("data_dir", "required")
	}

	// log
	if !slices.Contains([]string{"debug", "info", "warn", "error"}, c.Log.Level) {
		add("log.level", "must be debug, info, warn or error, got %q", c.Log.Level)
	}
	if !slices.Contains([]string{"json", "text"}, c.Log.Format) {
		add("log.format", "must be json or text, got %q", c.Log.Format)
	}
	if c.Log.OnRecordFailure != RecordRefuse && c.Log.OnRecordFailure != RecordContinue {
		add("log.on_record_failure", "must be refuse or continue, got %q", c.Log.OnRecordFailure)
	}
	if strings.TrimSpace(c.Log.RouteRecord) == "" {
		add("log.route_record", "required: \"stdout\" or a file path")
	}

	// limits
	if c.Limits.MaxBodyBytes <= 0 {
		add("limits.max_body_bytes", "must be positive")
	}
	if c.Limits.MaxConcurrentPerKey <= 0 {
		add("limits.max_concurrent_per_key", "must be positive")
	}
	if c.Limits.RequestsPerMinutePerKey <= 0 {
		add("limits.requests_per_minute_per_key", "must be positive")
	}
	if c.Limits.MaxResponseBytes <= 0 {
		add("limits.max_response_bytes", "must be positive")
	}
	if c.Limits.BackendFailures <= 0 {
		add("limits.backend_failures", "must be positive")
	}
	if c.Limits.BackendCooldown < 0 {
		add("limits.backend_cooldown", "must not be negative")
	}
	if c.Limits.AuthFailuresPerMinute < 0 {
		add("limits.auth_failures_per_minute", "must not be negative (0 turns the throttle off)")
	}
	if c.Limits.KeyCacheTTL < 0 {
		add("limits.key_cache_ttl", "must not be negative (0 turns the cache off)")
	}
	if c.Limits.KeyCacheTTL > MaxKeyCacheTTL {
		add("limits.key_cache_ttl", "must be at most 1m, so a revoked key stops working within a minute")
	}

	// timeouts
	for _, t := range []struct {
		name string
		d    Duration
	}{
		{"connect", c.Timeouts.Connect},
		{"first_byte", c.Timeouts.FirstByte},
		{"stream_idle", c.Timeouts.StreamIdle},
		{"total", c.Timeouts.Total},
	} {
		if t.d <= 0 {
			add("timeouts."+t.name, "must be positive")
		}
	}

	// backends
	if len(c.Backends) == 0 {
		add("backends", "at least one backend is required")
	}
	seen := map[string]int{}
	for i, b := range c.Backends {
		p := fmt.Sprintf("backends[%d]", i)
		switch {
		case b.ID == "":
			add(p+".id", "required")
		case !backendIDRe.MatchString(b.ID):
			add(p+".id", "%q must be 1 to 32 lowercase letters, digits or dashes, starting with a letter or digit", b.ID)
		default:
			if j, dup := seen[b.ID]; dup {
				add(p+".id", "duplicate id %q (also backends[%d])", b.ID, j)
			} else {
				seen[b.ID] = i
			}
		}
		isPool := b.Kind == KindPool
		switch {
		case isPool && !c.Pool.Enabled:
			add(p+".kind", "pool needs pool.enabled: true")
		case isPool && (b.BaseURL != "" || b.HasCredential()):
			add(p, "a pool backend takes no base_url or credential; the coordinator reaches the machines")
		case b.Kind != KindOpenAI && b.Kind != KindAnthropic && !isPool:
			add(p+".kind", "must be openai or anthropic (or pool), got %q", b.Kind)
		}
		if !slices.Contains([]string{WhereOwn, WhereRented, WhereFrontier}, b.Where) {
			add(p+".where", "must be own, rented or frontier, got %q", b.Where)
		}
		u, urlErr := url.Parse(b.BaseURL)
		switch {
		case isPool:
		case b.BaseURL == "":
			add(p+".base_url", "required")
		case urlErr != nil:
			add(p+".base_url", "not a valid URL")
		case u.Scheme != "http" && u.Scheme != "https":
			add(p+".base_url", "scheme must be http or https, got %q", u.Scheme)
		case u.Host == "":
			add(p+".base_url", "must include a host")
		case u.User != nil:
			add(p+".base_url", "must not contain user information; name the credential with credential_env or credential_file")
		case u.RawQuery != "" || u.Fragment != "":
			add(p+".base_url", "must not contain a query or fragment")
		}
		if len(b.Models) == 0 {
			add(p+".models", "at least one model is required")
		}
		mseen := map[string]bool{}
		for j, m := range b.Models {
			mp := fmt.Sprintf("%s.models[%d]", p, j)
			switch {
			case strings.TrimSpace(m) == "":
				add(mp, "must not be empty")
			case mseen[m]:
				add(mp, "duplicate model %q", m)
			}
			mseen[m] = true
		}
		for _, m := range slices.Sorted(maps.Keys(b.Prices)) {
			pr := b.Prices[m]
			pp := fmt.Sprintf("%s.prices[%q]", p, m)
			if !mseen[m] {
				add(pp, "backend %q does not list model %q", b.ID, m)
			}
			if pr.InputPerMTok < 0 || pr.OutputPerMTok < 0 || math.IsNaN(pr.InputPerMTok) || math.IsNaN(pr.OutputPerMTok) {
				add(pp, "prices must not be negative")
			}
		}
		if b.AnthropicVersion != "" && b.Kind != KindAnthropic {
			add(p+".anthropic_version", "only applies to anthropic backends")
		} else if b.AnthropicVersion != "" && !versionRe.MatchString(b.AnthropicVersion) {
			add(p+".anthropic_version", "%q is not a version string such as %q", b.AnthropicVersion, DefaultAnthropicVersion)
		}
		onlyFor := func(field, kind string, set bool) bool {
			if set && b.Protocol() != kind && (b.Kind == KindOpenAI || b.Kind == KindAnthropic || b.Kind == KindPool) {
				add(p+"."+field, "only applies to %s backends", kind)
				return false
			}
			return set
		}
		if onlyFor("default_max_tokens", KindAnthropic, b.DefaultMaxTokens != 0) && b.DefaultMaxTokens < 0 {
			add(p+".default_max_tokens", "must be positive")
		}
		if b.ImageURLs != ImageURLsAllow && b.ImageURLs != ImageURLsRefuse {
			add(p+".image_urls", "must be allow or refuse, got %q", b.ImageURLs)
		}
		if onlyFor("sampling", KindAnthropic, b.Sampling != "") && b.Sampling != SamplingDrop && b.Sampling != SamplingKeep {
			add(p+".sampling", "must be drop or keep, got %q", b.Sampling)
		}
		if onlyFor("max_tokens_field", KindOpenAI, b.MaxTokensField != "") && b.MaxTokensField != MaxTokensField && b.MaxTokensField != MaxCompletionField {
			add(p+".max_tokens_field", "must be max_tokens or max_completion_tokens, got %q", b.MaxTokensField)
		}
		onlyFor("stream_usage", KindOpenAI, b.StreamUsage != nil)
		if onlyFor("reasoning_effort", KindOpenAI, b.ReasoningEffort != "") && b.ReasoningEffort != EffortSend && b.ReasoningEffort != EffortDrop {
			add(p+".reasoning_effort", "must be send or drop, got %q", b.ReasoningEffort)
		}
		if b.CredentialEnv != "" && b.CredentialFile != "" {
			add(p, "set credential_env or credential_file, not both")
		}
		if b.CredentialEnv != "" && !envNameRe.MatchString(b.CredentialEnv) {
			add(p+".credential_env", "must be the name of an environment variable, not the credential itself")
		}
		if urlErr == nil && u.Scheme == "http" && b.HasCredential() && !b.AllowInsecure && !IsLoopbackHost(u.Hostname()) {
			add(p+".base_url", "sends a credential over plain http to a non-loopback host; use https, or set allow_insecure: true")
		}
	}

	c.Pool.validate(add)

	// routing
	rseen := map[string]int{}
	for i, r := range c.Routing.Rules {
		p := fmt.Sprintf("routing.rules[%d]", i)
		switch {
		case r.Name == "":
			add(p+".name", "required")
		case !ruleNameRe.MatchString(r.Name):
			add(p+".name", "%q must be 1 to 64 letters, digits, dots, dashes or underscores", r.Name)
		default:
			if j, dup := rseen[r.Name]; dup {
				add(p+".name", "duplicate rule name %q (also routing.rules[%d])", r.Name, j)
			} else {
				rseen[r.Name] = i
			}
		}
		if msg := modelPatternProblem(r.Match.Model); msg != "" {
			add(p+".match.model", "%s, got %q", msg, r.Match.Model)
		}
		if strings.Contains(r.Match.Repo, "*") {
			add(p+".match.repo", `"*" is not a repo name (leave match.repo empty to match any repo)`)
		}
		if r.Match.Task != "" && !slices.Contains(Tasks, r.Match.Task) {
			add(p+".match.task", "must be empty, build, verify or research, got %q", r.Match.Task)
		}
		if len(r.Targets) == 0 {
			add(p+".targets", "at least one target is required")
		}
		for j, t := range r.Targets {
			tp := fmt.Sprintf("%s.targets[%d]", p, j)
			b, ok := c.Backend(t.Backend)
			switch {
			case t.Backend == "":
				add(tp+".backend", "required")
			case !ok:
				add(tp+".backend", "no backend with id %q", t.Backend)
			case t.Model == "":
				add(tp+".model", "required")
			case !b.Serves(t.Model):
				add(tp+".model", "backend %q does not list model %q", t.Backend, t.Model)
			}
		}
		if r.Fallback != FallbackNone && r.Fallback != FallbackUnavailable {
			add(p+".fallback", "must be none or unavailable, got %q", r.Fallback)
		}
	}
	a := c.Routing.Affinity
	if a.TTL.D() <= 0 {
		add("routing.affinity.ttl", "must be more than 0, got %s", a.TTL)
	}
	if a.MaxConversations < 1 || a.MaxConversations > 10_000_000 {
		add("routing.affinity.max_conversations", "must be from 1 to 10000000, got %d", a.MaxConversations)
	}
	for i, h := range a.SessionHeaders {
		if !headerNameRe.MatchString(h) {
			add(fmt.Sprintf("routing.affinity.session_headers[%d]", i), "%q is not a header name", h)
		}
	}
	c.validateRepos(add)
	c.validateClassify(add)
	return errs
}

var headerNameRe = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]{1,128}$")

// MaxRepoPaths caps paths and remotes per repo, which bounds detection.
const MaxRepoPaths = 32

func (c *Config) validateRepos(add func(path, format string, args ...any)) {
	seen := map[string]int{}
	for i, r := range c.Repos {
		p := fmt.Sprintf("repos[%d]", i)
		switch {
		case r.Name == "":
			add(p+".name", "required")
		case !ruleNameRe.MatchString(r.Name):
			add(p+".name", "%q must be 1 to 64 letters, digits, dots, dashes or underscores", r.Name)
		default:
			if j, dup := seen[r.Name]; dup {
				add(p+".name", "duplicate repo name %q (also repos[%d])", r.Name, j)
			} else {
				seen[r.Name] = i
			}
		}
		if len(r.Paths) > MaxRepoPaths || len(r.Remotes) > MaxRepoPaths {
			add(p, "at most %d paths and %d remotes", MaxRepoPaths, MaxRepoPaths)
		}
		for j, s := range r.Paths {
			t := strings.Trim(s, "/")
			if t == "" || strings.Contains(s, "//") || strings.ContainsAny(s, "\\*\n") || strings.HasPrefix(s, "/") {
				add(fmt.Sprintf("%s.paths[%d]", p, j), "must be a folder name or a relative path suffix such as \"work/payments-api\", got %q", s)
			}
		}
		for j, s := range r.Remotes {
			if len(strings.TrimSpace(s)) < 4 {
				add(fmt.Sprintf("%s.remotes[%d]", p, j), "must be a part of a remote URL of at least 4 characters, got %q", s)
			}
		}
	}
}

func (c *Config) validateClassify(add func(path, format string, args ...any)) {
	seen := map[string]int{}
	for i, r := range c.Classify.Rules {
		p := fmt.Sprintf("classify.rules[%d]", i)
		switch {
		case r.Name == "":
			add(p+".name", "required")
		case !ruleNameRe.MatchString(r.Name):
			add(p+".name", "%q must be 1 to 64 letters, digits, dots, dashes or underscores", r.Name)
		default:
			if j, dup := seen[r.Name]; dup {
				add(p+".name", "duplicate rule name %q (also classify.rules[%d])", r.Name, j)
			} else {
				seen[r.Name] = i
			}
		}
		if !slices.Contains(Tasks, r.Task) {
			add(p+".task", "must be build, verify or research, got %q", r.Task)
		}
		m := r.Match
		if msg := modelPatternProblem(m.Model); msg != "" {
			add(p+".match.model", "%s, got %q", msg, m.Model)
		}
		if len(m.UserAgent) > 256 || strings.ContainsFunc(m.UserAgent, func(r rune) bool { return !unicode.IsPrint(r) }) {
			add(p+".match.user_agent", "must be at most 256 printable characters, got %q", m.UserAgent)
		}
		for _, s := range m.SystemContains {
			if s == "" {
				add(p+".match.system_contains", "an empty string matches everything; remove it")
			}
		}
		if m.Model == "" && m.UserAgent == "" && m.HasTools == nil && len(m.ToolsAny)+len(m.ToolsAll)+len(m.ToolsNone)+len(m.SystemContains) == 0 {
			add(p+".match", "at least one condition is required")
		}
	}
}

// IsLoopbackHost reports whether host (a name or IP, without port) is
// loopback. An empty host means every interface and is not loopback.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
