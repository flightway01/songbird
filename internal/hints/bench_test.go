package hints

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/flightway01/songbird/internal/backend"
	"github.com/flightway01/songbird/internal/config"
)

// benchBody is shaped like a coding tool's request: a 12 KB system prompt
// naming the working folder, a dozen tools with schemas, a few turns.
func benchBody(b *testing.B) []byte {
	sys := "You are a coding assistant.\n" + strings.Repeat("Follow the project's conventions and keep changes small. ", 200) +
		"\nWorking directory: /home/dev/src/payments-api\n"
	var tools []map[string]any
	for _, n := range []string{"Read", "Grep", "Glob", "Edit", "Write", "Bash", "WebFetch", "TodoWrite", "Task", "NotebookEdit", "LS", "MultiEdit"} {
		tools = append(tools, map[string]any{"name": n, "input_schema": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}})
	}
	raw, err := json.Marshal(map[string]any{"model": "songbird", "max_tokens": 64, "metadata": map[string]any{"user_id": "u"},
		"system": []map[string]any{{"type": "text", "text": sys}}, "tools": tools,
		"messages": []map[string]any{{"role": "user", "content": "Please add a retry to the payment client."}}})
	if err != nil {
		b.Fatal(err)
	}
	return raw
}

func BenchmarkHintsPerRequest(b *testing.B) {
	raw := benchBody(b)
	yes := true
	m := NewRepoMatcher([]config.Repo{{Name: "payments", Paths: []string{"payments-api"}, Remotes: []string{"github.com/example/payments-api"}}, {Name: "web", Paths: []string{"work/web"}}})
	rules := []config.ClassifyRule{{Name: "ro", Task: "research", Match: config.ClassifyMatch{HasTools: &yes, ToolsNone: []string{"Edit", "Write", "Bash"}}}}
	body, _ := backend.ParseBody(raw)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for b.Loop() {
		f := Extract(body)
		m.Detect(f.System, f.FirstUser)
		Classify(rules, &f, "songbird", "")
		ConversationKey("k", SessionHint(http.Header{}, config.DefaultSessionHeaders, &f), &f)
	}
}

func BenchmarkParseBody(b *testing.B) {
	raw := benchBody(b)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for b.Loop() {
		backend.ParseBody(raw)
	}
}

func BenchmarkHintParts(b *testing.B) {
	raw := benchBody(b)
	m := NewRepoMatcher([]config.Repo{{Name: "payments", Paths: []string{"payments-api"}, Remotes: []string{"github.com/example/payments-api"}}, {Name: "web", Paths: []string{"work/web"}}})
	body, _ := backend.ParseBody(raw)
	f := Extract(body)
	b.Run("extract", func(b *testing.B) {
		for b.Loop() {
			Extract(body)
		}
	})
	b.Run("detect", func(b *testing.B) {
		for b.Loop() {
			m.Detect(f.System, f.FirstUser)
		}
	})
	b.Run("key", func(b *testing.B) {
		for b.Loop() {
			ConversationKey("k", "m:u", &f)
		}
	})
}
