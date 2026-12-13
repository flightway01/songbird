package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func noEnv(string) string { return "" }

const minimal = `
backends:
  - id: local
    kind: openai
    base_url: "http://127.0.0.1:11434/v1"
    where: own
    models: ["m1"]
routing:
  rules:
    - name: default
      match: {model: songbird}
      targets: [{backend: local, model: m1}]
`

func writeFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "songbird.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExampleConfigIsValid(t *testing.T) {
	t.Parallel()
	cfg, err := Load(filepath.Join("..", "..", "songbird.example.yaml"), noEnv)
	if err != nil {
		t.Fatalf("example config does not validate:\n%v", err)
	}
	if len(cfg.Backends) != 2 || len(cfg.Routing.Rules) == 0 {
		t.Fatalf("example config lost its backends or rules: %+v", cfg)
	}
	var withEnv bool
	for _, b := range cfg.Backends {
		if b.CredentialEnv != "" {
			withEnv = true
		}
	}
	if !withEnv {
		t.Error("example config should show a credential named by environment variable")
	}
}

func TestMinimalGetsDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := Load(writeFile(t, minimal), noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Listen != "127.0.0.1:8080" || cfg.Limits.MaxBodyBytes != 32<<20 ||
		cfg.Limits.KeyCacheTTL.D() != 5*time.Second || cfg.Timeouts.Total.D() != 30*time.Minute {
		t.Errorf("defaults not applied: %+v", cfg)
	}
	if cfg.Routing.Rules[0].Fallback != FallbackNone {
		t.Errorf("fallback default = %q", cfg.Routing.Rules[0].Fallback)
	}
	if !filepath.IsAbs(cfg.DataDir) {
		t.Errorf("data_dir not resolved against the config directory: %q", cfg.DataDir)
	}
}

func TestEnvOverrides(t *testing.T) {
	t.Parallel()
	env := map[string]string{EnvListen: "127.0.0.1:9999", EnvDataDir: "/var/lib/sb"}
	cfg, err := Load(writeFile(t, minimal), func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Listen != "127.0.0.1:9999" || cfg.DataDir != "/var/lib/sb" {
		t.Errorf("overrides not applied: listen=%q data_dir=%q", cfg.Server.Listen, cfg.DataDir)
	}
	// An override is validated like the file.
	env[EnvListen] = "0.0.0.0:8080"
	if _, err := Load(writeFile(t, minimal), func(k string) string { return env[k] }); err == nil {
		t.Error("non-loopback listen from the environment was accepted without TLS")
	}
	if got := ResolvePath("", func(k string) string { return map[string]string{EnvConfig: "/x.yaml"}[k] }); got != "/x.yaml" {
		t.Errorf("ResolvePath env = %q", got)
	}
	if got := ResolvePath("a.yaml", func(string) string { return "/x.yaml" }); got != "a.yaml" {
		t.Errorf("ResolvePath flag = %q", got)
	}
	if got := ResolvePath("", noEnv); got != DefaultPath {
		t.Errorf("ResolvePath default = %q", got)
	}
}

// errorsOf loads body and returns the rendered errors, one per line.
func errorsOf(t *testing.T, body string) []string {
	t.Helper()
	_, err := Load(writeFile(t, body), noEnv)
	if err == nil {
		return nil
	}
	var es Errors
	if !errors.As(err, &es) {
		t.Fatalf("error is %T, want Errors: %v", err, err)
	}
	return strings.Split(es.Error(), "\n")
}

func wantAll(t *testing.T, got []string, wants ...string) {
	t.Helper()
	all := strings.Join(got, "\n")
	for _, w := range wants {
		if !strings.Contains(all, w) {
			t.Errorf("errors do not contain %q; got:\n%s", w, all)
		}
	}
}

func TestStrictDecoding(t *testing.T) {
	t.Parallel()
	body := `
server:
  listen: "127.0.0.1:8080"
  bogus: 1
  shutdown_grace: 30
log:
  level: info
  level: debug
limits:
  max_body_bytes: "big"
  key_cache_ttl: "soon"
` + minimal
	got := errorsOf(t, body)
	wantAll(t, got,
		"server.bogus (line 4): unknown field bogus",
		"server.shutdown_grace (line 5): duration must be a string",
		`log.level (line 8): mapping key "level" already defined`,
		"limits.max_body_bytes (line 10)",
		`limits.key_cache_ttl (line 11): invalid duration "soon"`,
	)
	if len(got) != 5 {
		t.Errorf("want 5 errors reported at once, got %d:\n%s", len(got), strings.Join(got, "\n"))
	}
}

func TestEmptyAndMalformed(t *testing.T) {
	t.Parallel()
	wantAll(t, errorsOf(t, ""), "config file is empty")
	wantAll(t, errorsOf(t, "server: [unclosed"), "yaml:")
	wantAll(t, errorsOf(t, minimal+"\n---\nserver: {}\n"), "exactly one YAML document")
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml"), noEnv); err == nil {
		t.Error("missing file accepted")
	}
}

func TestValidationReportsEverything(t *testing.T) {
	t.Parallel()
	body := `
server:
  listen: "0.0.0.0:8080"
  tls: {cert_file: "c.pem"}
  shutdown_grace: -1s
data_dir: ""
log: {level: loud, format: xml, route_record: ""}
limits: {max_body_bytes: 0, max_concurrent_per_key: 0, requests_per_minute_per_key: -1, key_cache_ttl: -1s}
timeouts: {connect: 0s, first_byte: 0s, stream_idle: 0s, total: 0s}
backends:
  - id: Local_1
    kind: grpc
    base_url: "ftp://example.com"
    where: cloud
    models: []
  - id: remote
    kind: openai
    base_url: "http://10.0.0.5:8000/v1"
    where: rented
    models: ["a", "a", ""]
    credential_env: "sk-not-a-name"
    credential_file: "/etc/key"
  - id: remote
    kind: anthropic
    base_url: "https://user:pw@example.com/v1"
    where: frontier
    models: ["b"]
routing:
  rules:
    - name: r1
      match: {task: deploy}
      targets: []
      fallback: sometimes
    - name: r1
      targets:
        - {backend: nowhere, model: x}
        - {backend: remote, model: zzz}
        - {backend: "", model: x}
`
	got := errorsOf(t, body)
	wantAll(t, got,
		"server.tls.key_file: required",
		"server.shutdown_grace: must not be negative",
		"data_dir: required",
		`log.level: must be debug, info, warn or error, got "loud"`,
		"log.format:",
		"log.route_record: required",
		"limits.max_body_bytes: must be positive",
		"limits.max_concurrent_per_key: must be positive",
		"limits.requests_per_minute_per_key: must be positive",
		"limits.key_cache_ttl: must not be negative",
		"timeouts.connect: must be positive",
		"timeouts.total: must be positive",
		"backends[0].id:",
		"backends[0].kind: must be openai or anthropic",
		`backends[0].base_url: scheme must be http or https, got "ftp"`,
		"backends[0].where:",
		"backends[0].models: at least one model",
		"backends[1].models[1]: duplicate model",
		"backends[1].models[2]: must not be empty",
		"backends[1]: set credential_env or credential_file, not both",
		"backends[1].credential_env: must be the name of an environment variable",
		"backends[1].base_url: sends a credential over plain http to a non-loopback host",
		`backends[2].id: duplicate id "remote"`,
		"backends[2].base_url: must not contain user information",
		"routing.rules[0].match.task:",
		"routing.rules[0].targets: at least one target",
		"routing.rules[0].fallback:",
		`routing.rules[1].name: duplicate rule name "r1"`,
		`routing.rules[1].targets[0].backend: no backend with id "nowhere"`,
		`routing.rules[1].targets[1].model: backend "remote" does not list model "zzz"`,
		"routing.rules[1].targets[2].backend: required",
	)
}

func TestListenRule(t *testing.T) {
	t.Parallel()
	cases := []struct {
		server string
		ok     bool
	}{
		{`listen: "127.0.0.1:8080"`, true},
		{`listen: "localhost:8080"`, true},
		{`listen: "[::1]:8080"`, true},
		{`listen: "0.0.0.0:8080"`, false},
		{`listen: ":8080"`, false},
		{`listen: "192.168.1.10:8080"`, false},
		{"listen: \"0.0.0.0:8080\"\n  behind_tls_proxy: true", true},
		{"listen: \"0.0.0.0:8443\"\n  tls: {cert_file: c.pem, key_file: k.pem}", true},
		{`listen: "nonsense"`, false},
		{`listen: "127.0.0.1:99999"`, false},
	}
	for _, c := range cases {
		got := errorsOf(t, "server:\n  "+c.server+"\n"+minimal)
		if (len(got) == 0) != c.ok {
			t.Errorf("%s: ok=%v, errors=%v", c.server, len(got) == 0, got)
		}
	}
}

func TestCredentialRule(t *testing.T) {
	t.Parallel()
	backend := func(url, extra string) string {
		return `
backends:
  - id: b
    kind: openai
    base_url: "` + url + `"
    where: rented
    models: [m]
` + extra
	}
	cases := []struct {
		name string
		body string
		ok   bool
	}{
		{"https with credential", backend("https://example.com/v1", "    credential_env: KEY\n"), true},
		{"http no credential", backend("http://10.0.0.5/v1", ""), true},
		{"http loopback with credential", backend("http://127.0.0.1:8000/v1", "    credential_file: /k\n"), true},
		{"http remote with credential", backend("http://10.0.0.5/v1", "    credential_env: KEY\n"), false},
		{"http remote with credential file", backend("http://example.com/v1", "    credential_file: /k\n"), false},
		{"http remote allowed", backend("http://10.0.0.5/v1", "    credential_env: KEY\n    allow_insecure: true\n"), true},
	}
	for _, c := range cases {
		got := errorsOf(t, c.body)
		if (len(got) == 0) != c.ok {
			t.Errorf("%s: ok=%v, errors=%v", c.name, len(got) == 0, got)
		}
	}
}

func TestRelativePaths(t *testing.T) {
	t.Parallel()
	body := "data_dir: d\nlog: {route_record: r.jsonl}\n" + minimal
	p := writeFile(t, body)
	cfg, err := Load(p, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(p)
	if cfg.DataDir != filepath.Join(dir, "d") || cfg.Log.RouteRecord != filepath.Join(dir, "r.jsonl") {
		t.Errorf("paths not resolved: %q %q", cfg.DataDir, cfg.Log.RouteRecord)
	}
	cfg2, err := Load(writeFile(t, minimal), noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Log.RouteRecord != "stdout" {
		t.Errorf("stdout was treated as a path: %q", cfg2.Log.RouteRecord)
	}
}

func TestHelpers(t *testing.T) {
	t.Parallel()
	cfg, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	if b, ok := cfg.Backend("local"); !ok || !b.Serves("m1") || b.Serves("m2") || b.HasCredential() {
		t.Errorf("Backend/Serves/HasCredential wrong: %+v %v", b, ok)
	}
	if _, ok := cfg.Backend("none"); ok {
		t.Error("found a backend that does not exist")
	}
	if Duration(time.Second).String() != "1s" {
		t.Error("Duration.String")
	}
	if v, _ := Duration(time.Second).MarshalYAML(); v != "1s" {
		t.Error("Duration.MarshalYAML")
	}
	if (FieldError{Message: "m"}).Error() != "m" || (FieldError{Line: 2, Message: "m"}).Error() != "line 2: m" {
		t.Error("FieldError formatting")
	}
}

func TestRelaySettings(t *testing.T) {
	t.Parallel()
	cfg, err := Load(writeFile(t, `
backends:
  - {id: an, kind: anthropic, base_url: "https://example.com", where: frontier, models: [a]}
`), noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := cfg.Backend("an"); b.AnthropicVersion != DefaultAnthropicVersion {
		t.Errorf("anthropic_version default = %q", b.AnthropicVersion)
	}
	if cfg.Limits.MaxResponseBytes != 64<<20 || cfg.Limits.BackendFailures != 3 || cfg.Limits.BackendCooldown.D() != 30*time.Second {
		t.Errorf("relay limit defaults: %+v", cfg.Limits)
	}
	got := errorsOf(t, `
limits: {max_response_bytes: 0, backend_failures: 0, backend_cooldown: -1s}
backends:
  - {id: a, kind: openai, base_url: "http://127.0.0.1/v1", where: own, models: [m], anthropic_version: "2026-10-21"}
  - {id: b, kind: anthropic, base_url: "http://127.0.0.1", where: own, models: [m], anthropic_version: "bad version!"}
`)
	wantAll(t, got,
		"limits.max_response_bytes: must be positive",
		"limits.backend_failures: must be positive",
		"limits.backend_cooldown: must not be negative",
		"backends[0].anthropic_version: only applies to anthropic backends",
		`backends[1].anthropic_version: "bad version!" is not a version string`,
	)
}

func TestTranslationSettings(t *testing.T) {
	t.Parallel()
	cfg, err := Load(writeFile(t, `
backends:
  - {id: an, kind: anthropic, base_url: "https://example.com", where: frontier, models: [a]}
  - {id: oa, kind: openai, base_url: "http://127.0.0.1/v1", where: own, models: [m]}
  - {id: ob, kind: openai, base_url: "http://127.0.0.1/v1", where: own, models: [m], stream_usage: false, max_tokens_field: max_completion_tokens}
`), noEnv)
	if err != nil {
		t.Fatal(err)
	}
	an, _ := cfg.Backend("an")
	oa, _ := cfg.Backend("oa")
	ob, _ := cfg.Backend("ob")
	if an.DefaultMaxTokens != DefaultMaxTokens || an.Sampling != SamplingDrop || an.MaxTokensField != "" {
		t.Errorf("anthropic defaults: %+v", an)
	}
	if oa.MaxTokensField != MaxTokensField || !oa.WantsStreamUsage() || oa.Sampling != "" || oa.DefaultMaxTokens != 0 {
		t.Errorf("openai defaults: %+v", oa)
	}
	if ob.MaxTokensField != MaxCompletionField || ob.WantsStreamUsage() {
		t.Errorf("openai settings: %+v", ob)
	}
	got := errorsOf(t, `
backends:
  - {id: a, kind: openai, base_url: "http://127.0.0.1/v1", where: own, models: [m], default_max_tokens: 5, sampling: keep, max_tokens_field: tokens}
  - {id: b, kind: anthropic, base_url: "http://127.0.0.1", where: own, models: [m], max_tokens_field: max_tokens, stream_usage: true, sampling: maybe, default_max_tokens: -1}
`)
	wantAll(t, got,
		"backends[0].default_max_tokens: only applies to anthropic backends",
		"backends[0].sampling: only applies to anthropic backends",
		`backends[0].max_tokens_field: must be max_tokens or max_completion_tokens, got "tokens"`,
		"backends[1].max_tokens_field: only applies to openai backends",
		"backends[1].stream_usage: only applies to openai backends",
		`backends[1].sampling: must be drop or keep, got "maybe"`,
		"backends[1].default_max_tokens: must be positive",
	)
}

func TestModelPatterns(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		pattern, name string
		want          bool
	}{
		{"*", "anything", true},
		{"*", "", true},
		{"claude-*", "claude-x", true},
		{"claude-*", "claude-", true},
		{"claude-*", "my-claude-x", false},
		{"*-mini", "gpt-mini", true},
		{"*-mini", "gpt-mini-2", false},
		{"a*b*c", "aXbYc", true},
		{"a*b*c", "abc", true},
		{"a*b*c", "acb", false},
		{"ab*ba", "aba", false},
		{"exact", "exact", true},
		{"exact", "exactly", false},
	} {
		if got := MatchModel(c.pattern, c.name); got != c.want {
			t.Errorf("MatchModel(%q, %q) = %v", c.pattern, c.name, got)
		}
	}
	got := errorsOf(t, `
backends:
  - {id: a, kind: openai, base_url: "http://127.0.0.1/v1", where: own, models: [m]}
routing:
  rules:
    - {name: ok, match: {model: "gpt-*"}, targets: [{backend: a, model: m}]}
    - {name: slash, match: {model: "a/*"}, targets: [{backend: a, model: m}]}
    - {name: q, match: {model: "gpt-?*"}, targets: [{backend: a, model: m}]}
    - {name: sp, match: {model: "gpt *"}, targets: [{backend: a, model: m}]}
`)
	wantAll(t, got,
		`routing.rules[1].match.model: a pattern must not contain '/'`,
		`routing.rules[2].match.model: only '*' is special in a pattern`,
		`routing.rules[3].match.model: must not contain spaces or control characters`,
	)
	if strings.Contains(strings.Join(got, "\n"), "rules[0]") {
		t.Errorf("valid pattern rejected: %s", got)
	}
}

func TestImageURLsAndCacheCap(t *testing.T) {
	t.Parallel()
	cfg, err := Load(writeFile(t, `
backends:
  - {id: own, kind: openai, base_url: "http://127.0.0.1/v1", where: own, models: [m]}
  - {id: rent, kind: openai, base_url: "https://rented.example/v1", where: rented, models: [m]}
  - {id: fr, kind: anthropic, base_url: "https://example.com", where: frontier, models: [a]}
  - {id: open, kind: openai, base_url: "http://127.0.0.1/v1", where: own, models: [m], image_urls: allow}
`), noEnv)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"own": ImageURLsRefuse, "rent": ImageURLsRefuse, "fr": ImageURLsAllow, "open": ImageURLsAllow} {
		if b, _ := cfg.Backend(id); b.ImageURLs != want {
			t.Errorf("%s: image_urls %q, want %q", id, b.ImageURLs, want)
		}
	}
	got := errorsOf(t, `
limits: {key_cache_ttl: 2m}
backends:
  - {id: a, kind: openai, base_url: "http://127.0.0.1/v1", where: own, models: [m], image_urls: sometimes}
`)
	wantAll(t, got,
		"limits.key_cache_ttl: must be at most 1m",
		`backends[0].image_urls: must be allow or refuse, got "sometimes"`,
	)
}

func TestReasoningEffortSetting(t *testing.T) {
	t.Parallel()
	cfg, err := Load(writeFile(t, `
backends:
  - {id: own, kind: openai, base_url: "http://127.0.0.1/v1", where: own, models: [m]}
  - {id: rent, kind: openai, base_url: "https://rented.example/v1", where: rented, models: [m]}
  - {id: an, kind: anthropic, base_url: "https://example.com", where: frontier, models: [a]}
`), noEnv)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"own": EffortDrop, "rent": EffortSend, "an": ""} {
		if b, _ := cfg.Backend(id); b.ReasoningEffort != want {
			t.Errorf("%s: %q, want %q", id, b.ReasoningEffort, want)
		}
	}
	wantAll(t, errorsOf(t, `
backends:
  - {id: a, kind: openai, base_url: "http://127.0.0.1/v1", where: own, models: [m], reasoning_effort: maybe}
  - {id: b, kind: anthropic, base_url: "http://127.0.0.1", where: own, models: [m], reasoning_effort: send}
`), `backends[0].reasoning_effort: must be send or drop, got "maybe"`, "backends[1].reasoning_effort: only applies to openai backends")
}

func TestOnRecordFailure(t *testing.T) {
	t.Parallel()
	cfg, err := Load(writeFile(t, minimal), noEnv)
	if err != nil || cfg.Log.OnRecordFailure != RecordRefuse {
		t.Fatalf("default: %v %v", cfg, err)
	}
	wantAll(t, errorsOf(t, "log: {on_record_failure: ignore}\n"+minimal), `log.on_record_failure: must be refuse or continue, got "ignore"`)
}

func TestStarIsNotARepoName(t *testing.T) {
	t.Parallel()
	body := strings.Replace(minimal, "match: {model: songbird}", `match: {model: songbird, repo: "*"}`, 1)
	wantAll(t, errorsOf(t, body), "routing.rules[0].match.repo")
}

func TestPrices(t *testing.T) {
	t.Parallel()
	body := strings.Replace(minimal, `    models: ["m1"]`, `    models: ["m1"]
    prices: {m1: {input_per_mtok: 0.5, output_per_mtok: 2}}`, 1)
	cfg, err := Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := cfg.Backends[0].PriceOf("m1"); !ok || p.OutputPerMTok != 2 {
		t.Errorf("PriceOf: %+v %v", p, ok)
	}
	if p, ok := cfg.Backends[0].PriceOf("other"); !ok || p != (Price{}) {
		t.Errorf("own default: %+v %v", p, ok)
	}
	cfg.Backends[0].Where = WhereFrontier
	if _, ok := cfg.Backends[0].PriceOf("other"); ok {
		t.Error("an unpriced frontier model has no price")
	}
	bad := strings.Replace(minimal, `    models: ["m1"]`, `    models: ["m1"]
    prices: {m1: {input_per_mtok: -1}, m9: {output_per_mtok: 1}}`, 1)
	wantAll(t, errorsOf(t, bad), `backends[0].prices["m1"]: prices must not be negative`, `backends[0].prices["m9"]: backend "local" does not list model "m9"`)
}

func TestReposClassifyAffinity(t *testing.T) {
	t.Parallel()
	cfg, err := Load(writeFile(t, minimal+`
repos:
  - {name: payments}
  - {name: web, paths: [work/web], remotes: [github.com/acme/web]}
classify:
  rules:
    - {name: ro, task: research, match: {has_tools: true, tools_none: [Edit, Write]}}
`), noEnv)
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Routing.Affinity
	if !a.Enabled || a.TTL.D() != 30*time.Minute || a.MaxConversations != 100000 || len(a.SessionHeaders) != 2 {
		t.Errorf("affinity defaults: %+v", a)
	}
	if cfg.Repos[0].Paths[0] != "payments" || *cfg.Classify.Rules[0].Match.HasTools != true {
		t.Errorf("repos %+v classify %+v", cfg.Repos, cfg.Classify)
	}
	wantAll(t, errorsOf(t, minimal+`
repos:
  - {name: a, paths: [/abs, "x//y"], remotes: [gh]}
  - {name: a}
  - {name: "bad name"}
classify:
  rules:
    - {name: r, task: fix, match: {}}
    - {name: r, task: build, match: {model: "a b", system_contains: [""]}}
`),
		"repos[0].paths[0]", "repos[0].paths[1]", "repos[0].remotes[0]", `repos[1].name: duplicate repo name "a"`, "repos[2].name",
		"classify.rules[0].task", "classify.rules[0].match: at least one condition", `classify.rules[1].name: duplicate rule name "r"`,
		"classify.rules[1].match.model", "classify.rules[1].match.system_contains")
	wantAll(t, errorsOf(t, minimal+`  affinity: {ttl: 0s, max_conversations: 0, session_headers: ["bad header"]}
`), "routing.affinity.ttl", "routing.affinity.max_conversations", "routing.affinity.session_headers[0]")
}
