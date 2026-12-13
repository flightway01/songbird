package hints

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/flightway01/songbird/internal/backend"
	"github.com/flightway01/songbird/internal/config"
)

func parse(t *testing.T, s string) *backend.Body {
	t.Helper()
	b, err := backend.ParseBody([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestExtractBothProtocols(t *testing.T) {
	t.Parallel()
	an := parse(t, `{"model":"m","metadata":{"user_id":"{\"session_id\":\"s-1\"}"},
	  "system":[{"type":"text","text":"line one"},{"type":"text","text":"cwd: /a/b\u00e9"}],
	  "tools":[{"name":"Read","input_schema":{"properties":{"name":{"type":"string"}}}},{"name":"Edit"}],
	  "messages":[{"role":"user","content":[{"type":"image"},{"type":"text","text":"fix \"it\""}]},{"role":"user","content":"later"}]}`)
	f := Extract(an)
	if f.System != "line one\ncwd: /a/bé" || f.FirstUser != `fix "it"` || !slices.Equal(f.Tools, []string{"Read", "Edit"}) || f.MetaUser != `{"session_id":"s-1"}` {
		t.Errorf("anthropic: %+v", f)
	}
	oa := parse(t, `{"model":"m","user":"u-1","prompt_cache_key":"k-1",
	  "messages":[{"role":"system","content":"sys"},{"role":"developer","content":[{"type":"text","text":"dev"}]},{"content":"first","role":"user"}],
	  "tools":[{"type":"function","function":{"name":"Bash","parameters":{}}}]}`)
	f = Extract(oa)
	if f.System != "sys\ndev" || f.FirstUser != "first" || !slices.Equal(f.Tools, []string{"Bash"}) || f.User != "u-1" || f.CacheKey != "k-1" {
		t.Errorf("openai: %+v", f)
	}
	if f := Extract(parse(t, `{"model":"m"}`)); f.System != "" || f.HasTools() {
		t.Errorf("empty: %+v", f)
	}
}

func TestExtractIsBounded(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", 3*MaxText)
	var tools []string
	for range MaxTools + 50 {
		tools = append(tools, `{"name":"t"}`)
	}
	f := Extract(parse(t, `{"model":"m","system":"`+big+`","tools":[`+strings.Join(tools, ",")+`],"messages":[{"role":"user","content":[{"text":"`+big+`"},{"text":"more"}]}]}`))
	if len(f.System) != MaxText || len(f.FirstUser) != MaxText || len(f.Tools) != MaxTools {
		t.Errorf("system %d, first %d, tools %d", len(f.System), len(f.FirstUser), len(f.Tools))
	}
}

func TestStringPrefixEscapes(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		`"a\nb\t\"c\\d\/e"`:    "a\nb\t\"c\\d/e",
		`"\u00e9\ud83d\ude00"`: "é😀",
		`"\ud83d"`:             "\uFFFD",
		`3`:                    "",
	} {
		if got := stringPrefix([]byte(raw), 100); got != want {
			t.Errorf("%s: %q, want %q", raw, got, want)
		}
	}
	if got := stringPrefix([]byte(`"abcdef"`), 3); got != "abc" {
		t.Errorf("prefix: %q", got)
	}
}

func TestDetect(t *testing.T) {
	t.Parallel()
	m := NewRepoMatcher([]config.Repo{
		{Name: "pay", Paths: []string{"payments-api"}, Remotes: []string{"github.com/Acme/payments"}},
		{Name: "web", Paths: []string{"work/web", "site"}},
	})
	cases := []struct {
		text, name string
		ambiguous  bool
	}{
		{"Working directory: /Users/x/payments-api", "pay", false},
		{"cwd=/Users/x/payments-api/src/main.go.", "pay", false},
		{`open "C:\src\payments-api\x.go"`, "pay", false},
		{"/home/x/work/web", "web", false},
		{"/home/x/web", "", false},                      // "work/web" needs both segments
		{"/home/x/my-payments-api", "", false},          // whole segments only
		{"see payments-api/readme", "", false},          // not an absolute path
		{"https://example.com/payments-api", "", false}, // a URL, not a path
		{"remote: https://GITHUB.com/acme/payments.git", "pay", false},
		{"remote: git@github.com:acme/payments.git", "pay", false},
		{"/a/payments-api and /b/site", "", true},
		{"", "", false},
	}
	for _, c := range cases {
		name, amb := m.Detect(c.text)
		if name != c.name || amb != c.ambiguous {
			t.Errorf("%q: %q %v, want %q %v", c.text, name, amb, c.name, c.ambiguous)
		}
	}
	// Two texts are read together.
	if name, amb := m.Detect("/x/payments-api", "/y/site"); name != "" || !amb {
		t.Errorf("two texts: %q %v", name, amb)
	}
	// Only MaxPaths paths are examined.
	text := strings.Repeat("/x/y ", MaxPaths) + "/x/payments-api"
	if name, _ := m.Detect(text); name != "" {
		t.Errorf("examined more than %d paths", MaxPaths)
	}
	if name, _ := (*RepoMatcher)(nil).Detect("/x/payments-api"); name != "" {
		t.Error("nil matcher")
	}
}

func TestClassify(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	rules := []config.ClassifyRule{
		{Name: "chat", Task: "research", Match: config.ClassifyMatch{HasTools: &no, Model: "fast-*"}},
		{Name: "ro", Task: "research", Match: config.ClassifyMatch{HasTools: &yes, ToolsNone: []string{"Edit", "Write"}}},
		{Name: "tests", Task: "verify", Match: config.ClassifyMatch{ToolsAll: []string{"Edit", "Bash"}, SystemContains: []string{"run the tests"}}},
		{Name: "any", Task: "build", Match: config.ClassifyMatch{ToolsAny: []string{"Write", "MultiEdit"}, UserAgent: "tool/*"}},
	}
	cases := []struct {
		f          Facts
		model, ua  string
		task, rule string
	}{
		{Facts{}, "fast-1", "", "research", "chat"},
		{Facts{}, "slow", "", "", ""},
		{Facts{Tools: []string{"Read"}}, "m", "", "research", "ro"},
		{Facts{Tools: []string{"Read", "Edit", "Bash"}, System: "please run the tests"}, "m", "", "verify", "tests"},
		{Facts{Tools: []string{"Read", "Edit", "Bash"}, System: "other"}, "m", "", "", ""},
		{Facts{Tools: []string{"Write"}}, "m", "tool/1.0 (x)", "build", "any"},
		{Facts{Tools: []string{"Write"}}, "m", "other/1.0", "", ""},
	}
	for i, c := range cases {
		task, rule := Classify(rules, &c.f, c.model, c.ua)
		if task != c.task || rule != c.rule {
			t.Errorf("case %d: %q %q, want %q %q", i, task, rule, c.task, c.rule)
		}
	}
}

func TestConversationKey(t *testing.T) {
	t.Parallel()
	f1 := &Facts{System: "s", Tools: []string{"b", "a"}, FirstUser: "q", User: "u"}
	f2 := &Facts{System: "s", Tools: []string{"a", "b"}, FirstUser: "q", User: "u"}
	h := http.Header{}
	hint := SessionHint(h, config.DefaultSessionHeaders, f1)
	if hint != "u:u" || ConversationKey("k", hint, f1) != ConversationKey("k", hint, f2) {
		t.Error("tool order changed the key")
	}
	if ConversationKey("k", hint, f1) == ConversationKey("k2", hint, f1) {
		t.Error("the API key is not part of the key")
	}
	if ConversationKey("k", "a", &Facts{System: "bc"}) == ConversationKey("k", "ab", &Facts{System: "c"}) {
		t.Error("parts are not delimited")
	}
	h.Set("x-session-id", "h1")
	if got := SessionHint(h, config.DefaultSessionHeaders, f1); got != "h:h1" {
		t.Errorf("header first: %q", got)
	}
	for f, want := range map[*Facts]string{
		{MetaUser: "m", CacheKey: "c", User: "u"}: "m:m",
		{CacheKey: "c", User: "u"}:                "c:c",
		{FirstUser: "q"}:                          "f:q",
	} {
		if got := SessionHint(http.Header{}, nil, f); got != want {
			t.Errorf("%+v: %q, want %q", f, got, want)
		}
	}
}
