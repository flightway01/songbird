package itest

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/pool/agent"
)

func (c *cluster) post(path, body string, hdr map[string]string) (int, string) {
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, c.gwURL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+c.gwKey)
	req.Header.Set("x-api-key", c.gwKey)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

// The context each request gets is the model's pool setting, whatever the
// slot count; it is reported in the machine's status; and a prompt longer
// than that is the request's fault: a 400 in the client's protocol that
// says so, with the machine left in service.
func TestContextPerRequestAndTooLongPrompts(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) {
		p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 1, MaxReplicas: 1, Context: 600}}
	})
	n := c.join("a", agentOpts{approve: true, slots: 4})
	id := n.a.MachineID()
	c.startGateway()
	waitFor(t, 10*time.Second, "ready", func() bool { return c.readyCount("m1") == 1 })
	if got := c.view(id).Context["m1"]; got != 600 {
		t.Fatalf("machine reports %d tokens of context per request, want 600 (not 600/4)", got)
	}

	// 500 words fit in 600 tokens per request even with 4 slots.
	words := func(n int) string { return strings.Repeat("word ", n) }
	ok := `{"model":"songbird","messages":[{"role":"user","content":"` + words(500) + `"}]}`
	if code, body := c.post("/v1/chat/completions", ok, nil); code != 200 {
		t.Fatalf("a prompt within the context: %d %s", code, body)
	}

	long := `{"model":"songbird","messages":[{"role":"user","content":"` + words(700) + `"}]}`
	for _, stream := range []bool{false, true} {
		body := long
		if stream {
			body = strings.Replace(long, `{"model"`, `{"stream":true,"model"`, 1)
		}
		code, out := c.post("/v1/chat/completions", body, nil)
		var e struct {
			Error struct{ Message, Type, Code string }
		}
		json.Unmarshal([]byte(out), &e)
		if code != 400 || e.Error.Code != "context_length_exceeded" || e.Error.Type != "invalid_request_error" ||
			!strings.Contains(e.Error.Message, "too long for model m1 as served") || !strings.Contains(e.Error.Message, "705 tokens") ||
			!strings.Contains(e.Error.Message, "600 tokens of context per request") {
			t.Fatalf("OpenAI client, stream=%v: %d %s", stream, code, out)
		}
	}
	// The same through the Anthropic-style endpoint: its own error shape.
	anth := `{"model":"songbird","max_tokens":50,"messages":[{"role":"user","content":"` + words(700) + `"}]}`
	code, out := c.post("/v1/messages", anth, map[string]string{"anthropic-version": "2023-06-01"})
	var ae struct {
		Type  string
		Error struct{ Type, Message string }
	}
	json.Unmarshal([]byte(out), &ae)
	if code != 400 || ae.Type != "error" || ae.Error.Type != "invalid_request_error" || !strings.Contains(ae.Error.Message, "too long for model m1 as served") {
		t.Fatalf("Anthropic client: %d %s", code, out)
	}

	if v := c.view(id); v.Resting {
		t.Fatal("a too-long prompt rested the machine")
	}
	if r := c.chat(context.Background(), true); r.status != 200 || !r.complete {
		t.Fatalf("next request: %d %s", r.status, r.body)
	}
	if strings.Contains(c.logs.String(), "resting machine") {
		t.Error("the coordinator rested a machine")
	}
}

// A model no machine has memory for is not placed, and the coordinator
// says so (rather than nothing happening).
func TestUnplaceableModelIsReported(t *testing.T) {
	c := newCluster(t, func(p *config.Pool) { p.Models = []config.PoolModel{{Name: "m1", MinReplicas: 1, MaxReplicas: 1}} })
	c.join("small", agentOpts{approve: true, mutate: func(o *agent.Options) { o.MemoryBudget = 1000 }})
	waitFor(t, 5*time.Second, "a warning", func() bool {
		return strings.Contains(c.logs.String(), "no eligible machine has the memory")
	})
	if c.readyCount("m1") != 0 {
		t.Error("placed on a machine without the memory")
	}
}
