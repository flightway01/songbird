package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/keys"
)

// hintRepos configures two repos for detection.
func hintRepos(c *config.Config) {
	c.Repos = []config.Repo{
		{Name: "payments", Paths: []string{"payments-api"}, Remotes: []string{"github.com/acme/payments"}},
		{Name: "web", Paths: []string{"work/web"}},
	}
}

// hintBody is an Anthropic-style request whose system prompt names a
// working folder.
func hintBody(model, system, firstUser string, tools ...string) string {
	var ts []string
	for _, t := range tools {
		ts = append(ts, fmt.Sprintf(`{"name":%q,"input_schema":{"type":"object"}}`, t))
	}
	sys, _ := json.Marshal(system)
	user, _ := json.Marshal(firstUser)
	return fmt.Sprintf(`{"model":%q,"max_tokens":10,"system":[{"type":"text","text":%s}],"tools":[%s],"messages":[{"role":"user","content":[{"type":"text","text":%s}]}]}`,
		model, sys, strings.Join(ts, ","), user)
}

func TestRepoDetectionOrder(t *testing.T) {
	t.Parallel()
	e := newRelay(t, hintRepos, nil)
	in := "Working directory: /home/dev/src/payments-api"
	both := in + "\nalso /x/work/web/app"
	locked, _, _ := keys.Create(context.Background(), e.store, keys.CreateParams{Name: "locked", DefaultRepo: "web", RepoLocked: true}, time.Now())
	plain, _, _ := keys.Create(context.Background(), e.store, keys.CreateParams{Name: "plain"}, time.Now())
	cases := []struct {
		name, key, system, header, wantRepo, wantSource string
	}{
		{"detected", e.key, in, "", "payments", "detected"},
		{"header wins over detection", e.key, in, "web", "web", "header"},
		{"lock wins over detection", locked, in, "", "web", "key_lock"},
		{"lock with its own repo in the header", locked, in, "web", "web", "key_lock"},
		{"key default when nothing matches", e.key, "no paths here /tmp/x", "", "repo-a", "key_default"},
		{"ambiguous falls to the default", e.key, both, "", "repo-a", "ambiguous"},
		{"ambiguous with no default", plain, both, "", "", "ambiguous"},
		{"none", plain, "nothing", "", "", "none"},
		{"remote", plain, "origin git@github.com:acme/payments.git", "", "payments", "detected"},
		{"a longer folder name is not the repo", plain, "cwd /src/payments-api-old", "", "", "none"},
	}
	for i, c := range cases {
		hdr := []string{"Authorization", "Bearer " + c.key, "anthropic-version", "2023-06-01"}
		if c.header != "" {
			hdr = append(hdr, HeaderRepo, c.header)
		}
		if r := e.do("POST", "/v1/messages", hintBody("claude", c.system, "hi"), hdr...); r.status != 200 {
			t.Errorf("%s: %d %s", c.name, r.status, r.body)
		}
		rec := e.records(i + 1)[i]
		if fmt.Sprint(rec["repo"]) != fmt.Sprint(orNil(c.wantRepo)) || rec["repo_source"] != c.wantSource {
			t.Errorf("%s: repo %v source %v, want %q %q", c.name, rec["repo"], rec["repo_source"], c.wantRepo, c.wantSource)
		}
	}
	// An explicit header naming another repo is still refused for a locked key.
	r := e.do("POST", "/v1/messages", hintBody("claude", in, "hi"), "Authorization", "Bearer "+locked, HeaderRepo, "payments")
	if r.status != 403 {
		t.Errorf("locked key, other repo in header: %d", r.status)
	}
	// The first user message is read too.
	r = e.do("POST", "/v1/messages", hintBody("claude", "", "please look at /Users/x/work/web/index.ts"), "Authorization", "Bearer "+plain)
	if rec := e.records(len(cases) + 2)[len(cases)+1]; r.status != 200 || rec["repo"] != "web" {
		t.Errorf("first message: %d %v", r.status, rec)
	}
}

func orNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func TestTaskFromRules(t *testing.T) {
	t.Parallel()
	yes := true
	e := newRelay(t, func(c *config.Config) {
		c.Classify.Rules = []config.ClassifyRule{
			{Name: "read-only-tools", Task: "research", Match: config.ClassifyMatch{HasTools: &yes, ToolsNone: []string{"Edit", "Write", "Bash"}}},
			{Name: "tester", Task: "verify", Match: config.ClassifyMatch{UserAgent: "test-runner/*", Model: "cla*"}},
		}
	}, nil)
	cases := []struct {
		body, ua, header, task, source, rule string
	}{
		{hintBody("claude", "s", "u", "Read", "Grep"), "", "", "research", "rule", "read-only-tools"},
		{hintBody("claude", "s", "u", "Read", "Edit"), "", "", "", "none", ""},
		{hintBody("claude", "s", "u"), "", "", "", "none", ""},
		{hintBody("claude", "s", "u", "Read"), "", "build", "build", "header", ""},
		{hintBody("claude", "s", "u"), "test-runner/2.1 (ci)", "", "verify", "rule", "tester"},
	}
	for i, c := range cases {
		hdr := e.bearer()
		if c.ua != "" {
			hdr = append(hdr, "User-Agent", c.ua)
		}
		if c.header != "" {
			hdr = append(hdr, HeaderTask, c.header)
		}
		if r := e.do("POST", "/v1/messages", c.body, hdr...); r.status != 200 {
			t.Errorf("case %d: %d %s", i, r.status, r.body)
		}
		rec := e.records(i + 1)[i]
		if fmt.Sprint(rec["task"]) != fmt.Sprint(orNil(c.task)) || rec["task_source"] != c.source || fmt.Sprint(rec["classify_rule"]) != fmt.Sprint(orNil(c.rule)) {
			t.Errorf("case %d: task %v source %v rule %v", i, rec["task"], rec["task_source"], rec["classify_rule"])
		}
	}
}

// oaConv is an OpenAI-style request in one conversation.
func oaConv(model, session, turn string) string {
	return fmt.Sprintf(`{"model":%q,"user":%q,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"first"},{"role":"assistant","content":"ok"},{"role":"user","content":%q}],"tools":[{"type":"function","function":{"name":"Read","parameters":{}}}]}`,
		model, session, turn)
}

func TestAffinityKeepsAConversation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := dir + "/table.json"
	writeFileT(t, path, `{"version":2,"generated":"2026-12-01T00:00:00Z","source":"test",
	 "cells":[{"repo":"*","task":"build","target":{"backend":"oa2","model":"m2"},"evidence":"build goes to m2"}]}`)
	e := newRelay(t, func(c *config.Config) {
		c.Routing.Affinity.Enabled = true
		c.Routing.TableFile = path
	}, nil)
	send := func(session, turn string, hdr ...string) resp {
		return e.do("POST", "/v1/chat/completions", oaConv("songbird", session, turn), append(e.bearer(), hdr...)...)
	}
	// First sight: the rule's first target.
	r := send("s1", "a")
	if r.header.Get(HeaderBackend) != "oa1" || r.header.Get(HeaderAffinity) != "new" {
		t.Fatalf("first: %s %s", r.header.Get(HeaderBackend), r.header.Get(HeaderAffinity))
	}
	// A later hint would pick oa2 from the table; the conversation stays.
	r = send("s1", "b", HeaderTask, "build")
	if r.header.Get(HeaderBackend) != "oa1" || r.header.Get(HeaderAffinity) != "kept" {
		t.Errorf("kept: %s %s", r.header.Get(HeaderBackend), r.header.Get(HeaderAffinity))
	}
	// Another conversation with that hint is decided afresh.
	r = send("s2", "a", HeaderTask, "build")
	if r.header.Get(HeaderBackend) != "oa2" || r.header.Get(HeaderAffinity) != "new" {
		t.Errorf("other conversation: %s %s", r.header.Get(HeaderBackend), r.header.Get(HeaderAffinity))
	}
	// The kept backend fails before the first byte: the request falls back
	// and the conversation moves with it.
	e.oa1.set(jsonReply(500, `{}`))
	r = send("s1", "c")
	if r.header.Get(HeaderBackend) != "oa2" || r.header.Get(HeaderAffinity) != "moved" {
		t.Errorf("fell back: %s %s", r.header.Get(HeaderBackend), r.header.Get(HeaderAffinity))
	}
	e.oa1.set(jsonReply(200, `{"id":"r"}`))
	r = send("s1", "d")
	if r.header.Get(HeaderBackend) != "oa2" || r.header.Get(HeaderAffinity) != "kept" {
		t.Errorf("after the move: %s %s", r.header.Get(HeaderBackend), r.header.Get(HeaderAffinity))
	}
	// Direct addressing has no affinity.
	r = e.do("POST", "/v1/chat/completions", oaConv("oa1/m1", "s1", "e"), e.bearer()...)
	if r.header.Get(HeaderAffinity) != "" {
		t.Errorf("direct: %q", r.header.Get(HeaderAffinity))
	}
	recs := e.records(6)
	conv := recs[0]["conversation"]
	if s, _ := conv.(string); !strings.HasPrefix(s, "conv_") || recs[1]["conversation"] != conv || recs[4]["conversation"] != conv {
		t.Errorf("conversation ids: %v %v %v", conv, recs[1]["conversation"], recs[4]["conversation"])
	}
	if recs[2]["conversation"] == conv || recs[5]["conversation"] != nil || recs[5]["affinity"] != nil {
		t.Errorf("records: %v / %v", recs[2], recs[5])
	}
}

// A conversation whose target the rule no longer allows (here: resting)
// moves; the session header outranks the body's hints.
func TestAffinityMovesOffARestingBackend(t *testing.T) {
	t.Parallel()
	e := newRelay(t, func(c *config.Config) { c.Routing.Affinity.Enabled = true }, nil)
	hdr := append(e.bearer(), "x-session-id", "abc")
	if r := e.do("POST", "/v1/chat/completions", oaConv("songbird", "u1", "a"), hdr...); r.header.Get(HeaderBackend) != "oa1" {
		t.Fatalf("first: %s", r.header.Get(HeaderBackend))
	}
	// Two failures from another conversation rest oa1.
	e.oa1.set(jsonReply(500, `{}`))
	for i := range 2 {
		e.do("POST", "/v1/chat/completions", oaConv("songbird", fmt.Sprint("other", i), "x"), e.bearer()...)
	}
	if !e.backends.Resting("oa1") {
		t.Fatal("oa1 not resting")
	}
	// Same session header, different user field: the same conversation.
	r := e.do("POST", "/v1/chat/completions", oaConv("songbird", "u2", "b"), hdr...)
	if r.header.Get(HeaderBackend) != "oa2" || r.header.Get(HeaderAffinity) != "moved" {
		t.Errorf("resting: %s %s", r.header.Get(HeaderBackend), r.header.Get(HeaderAffinity))
	}
}

// Nothing read from the request text reaches the record, the log or a
// response header.
func TestHintsLeakNothing(t *testing.T) {
	t.Parallel()
	yes := true
	e := newRelay(t, func(c *config.Config) {
		hintRepos(c)
		c.Routing.Affinity.Enabled = true
		c.Classify.Rules = []config.ClassifyRule{{Name: "ro", Task: "research", Match: config.ClassifyMatch{HasTools: &yes, SystemContains: []string{"MARKER-SYS"}}}}
	}, nil)
	const (
		sysMark  = "MARKER-SYS-1c2d"
		userMark = "MARKER-USER-3e4f"
		hdrMark  = "MARKER-HDR-5a6b"
		metaMark = "MARKER-META-7c8d"
	)
	body := fmt.Sprintf(`{"model":"claude","max_tokens":5,"metadata":{"user_id":"{\"session_id\":\"%s\"}"},"system":"%s cwd /home/%s/payments-api","tools":[{"name":"Read","input_schema":{}}],"messages":[{"role":"user","content":"%s in /srv/%s/work/web"}]}`,
		metaMark, sysMark, sysMark, userMark, userMark)
	for _, hdr := range [][]string{
		{"x-claude-code-session-id", hdrMark},
		{},
	} {
		r := e.do("POST", "/v1/messages", body, append(e.bearer(), hdr...)...)
		if r.status != 200 {
			t.Fatalf("%d %s", r.status, r.body)
		}
		for name, vals := range r.header {
			for _, m := range []string{sysMark, userMark, hdrMark, metaMark, "MARKER"} {
				if strings.Contains(strings.Join(vals, " "), m) {
					t.Errorf("response header %s carries %s", name, m)
				}
			}
		}
	}
	out := e.recs.String() + e.logs.String()
	for _, m := range []string{"MARKER", "payments-api", "/srv/", "session_id"} {
		if strings.Contains(out, m) {
			t.Errorf("%q found in the record or log:\n%s", m, out)
		}
	}
	rec := e.records(2)[0]
	if rec["repo_source"] != "ambiguous" || rec["task"] != "research" || rec["classify_rule"] != "ro" || rec["affinity"] != "new" {
		t.Errorf("record: %v", rec)
	}
}
