package translate

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// -update rewrites the "want" parts of the fixtures from the current code.
// Review the diff before keeping it.
var update = flag.Bool("update", false, "rewrite fixture expectations")

var fixedNow = time.Unix(1700000000, 0)

// sameJSON compares two JSON documents by meaning, not bytes.
func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatalf("bad JSON %q: %v", a, err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatalf("bad JSON %q: %v", b, err)
	}
	return reflect.DeepEqual(x, y)
}

func indent(b []byte) json.RawMessage {
	var out bytes.Buffer
	if json.Indent(&out, b, "  ", "  ") != nil {
		return b
	}
	return out.Bytes()
}

func files(t *testing.T, pattern string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join("testdata", pattern))
	if err != nil || len(m) == 0 {
		t.Fatalf("no fixtures match %s", pattern)
	}
	return m
}

// requestFixture is one request translation. Client is the protocol the
// client speaks; the backend speaks the other.
type requestFixture struct {
	Client   string          `json:"client"`
	Model    string          `json:"model"`
	Options  Options         `json:"options"`
	In       json.RawMessage `json:"in"`
	Want     json.RawMessage `json:"want"`
	Adjusted []string        `json:"adjusted"`
	// NoRoundTrip says why the round trip does not apply, if it does not.
	NoRoundTrip string `json:"no_round_trip,omitempty"`
}

func translateRequest(client string, body []byte, model string, o Options) (*Request, error) {
	if client == "openai" {
		return OpenAIToAnthropic(body, model, o)
	}
	return AnthropicToOpenAI(body, model, o)
}

func TestRequestFixtures(t *testing.T) {
	for _, f := range files(t, "requests/*.json") {
		t.Run(filepath.Base(f), func(t *testing.T) {
			raw, _ := os.ReadFile(f)
			var fx requestFixture
			if err := json.Unmarshal(raw, &fx); err != nil {
				t.Fatal(err)
			}
			got, err := translateRequest(fx.Client, fx.In, fx.Model, fx.Options)
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
			if *update {
				fx.Want, fx.Adjusted = indent(got.Body), got.Adjusted
				out, _ := json.MarshalIndent(fx, "", "  ")
				os.WriteFile(f, append(out, '\n'), 0o644)
				return
			}
			if !sameJSON(t, got.Body, fx.Want) {
				t.Errorf("body:\n got %s\nwant %s", got.Body, fx.Want)
			}
			if !reflect.DeepEqual(got.Adjusted, fx.Adjusted) {
				t.Errorf("adjusted: got %v want %v", got.Adjusted, fx.Adjusted)
			}
		})
	}
}

// refusalFixture lists bodies that must be refused, naming a field.
type refusalFixture struct {
	Name    string          `json:"name"`
	Options Options         `json:"options"`
	Body    json.RawMessage `json:"body"`
	Field   string          `json:"field"`
}

func TestRefusals(t *testing.T) {
	for _, client := range []string{"openai", "anthropic"} {
		raw, err := os.ReadFile(filepath.Join("testdata", "refusals_"+client+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var list []refusalFixture
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatal(err)
		}
		for _, fx := range list {
			t.Run(client+"/"+fx.Name, func(t *testing.T) {
				o := fx.Options
				if o.DefaultMaxTokens == 0 {
					o.DefaultMaxTokens = 100
				}
				_, err := translateRequest(client, fx.Body, "m", o)
				r, ok := IsRefusal(err)
				if !ok {
					t.Fatalf("not refused: %v", err)
				}
				if r.Field != fx.Field || r.Reason == "" {
					t.Errorf("field %q (%s), want %q", r.Field, r.Reason, fx.Field)
				}
			})
		}
	}
}

// responseFixture is one complete response translation. Client is the
// protocol the client speaks; In is the backend's answer.
type responseFixture struct {
	Client   string          `json:"client"`
	In       json.RawMessage `json:"in"`
	Want     json.RawMessage `json:"want"`
	Adjusted []string        `json:"adjusted"`
}

func translateResponse(client string, in []byte) ([]byte, Usage, []string, error) {
	if client == "openai" {
		return AnthropicResponseToOpenAI(in, fixedNow)
	}
	return OpenAIResponseToAnthropic(in)
}

func TestResponseFixtures(t *testing.T) {
	for _, f := range files(t, "responses/*.json") {
		t.Run(filepath.Base(f), func(t *testing.T) {
			raw, _ := os.ReadFile(f)
			var fx responseFixture
			if err := json.Unmarshal(raw, &fx); err != nil {
				t.Fatal(err)
			}
			got, _, adj, err := translateResponse(fx.Client, fx.In)
			if err != nil {
				t.Fatal(err)
			}
			if *update {
				fx.Want, fx.Adjusted = indent(got), adj
				out, _ := json.MarshalIndent(fx, "", "  ")
				os.WriteFile(f, append(out, '\n'), 0o644)
				return
			}
			if !sameJSON(t, got, fx.Want) {
				t.Errorf("response:\n got %s\nwant %s", got, fx.Want)
			}
			if !reflect.DeepEqual(adj, fx.Adjusted) {
				t.Errorf("adjusted: got %v want %v", adj, fx.Adjusted)
			}
		})
	}
}

// TestStopReasons checks every stop reason both ways, from the table in
// testdata.
func TestStopReasons(t *testing.T) {
	raw, err := os.ReadFile("testdata/stop_reasons.json")
	if err != nil {
		t.Fatal(err)
	}
	var tab struct {
		ToOpenAI    map[string]string `json:"anthropic_to_openai"`
		ToAnthropic map[string]string `json:"openai_to_anthropic"`
	}
	if err := json.Unmarshal(raw, &tab); err != nil {
		t.Fatal(err)
	}
	for an, oa := range tab.ToOpenAI {
		in := `{"type":"message","id":"m","model":"x","content":[{"type":"text","text":"hi"}],"stop_reason":"` + an + `","usage":{"input_tokens":1,"output_tokens":1}}`
		out, _, _, err := AnthropicResponseToOpenAI([]byte(in), fixedNow)
		if err != nil || !strings.Contains(string(out), `"finish_reason":"`+oa+`"`) {
			t.Errorf("%s: %s %v", an, out, err)
		}
		// And in a stream.
		s := NewToOpenAIStream(false, fixedNow)
		got := s.Event(Event{Data: []byte(`{"type":"message_delta","delta":{"stop_reason":"` + an + `"},"usage":{"output_tokens":1}}`)})
		if !strings.Contains(string(got), `"finish_reason":"`+oa+`"`) {
			t.Errorf("stream %s: %s", an, got)
		}
	}
	for oa, an := range tab.ToAnthropic {
		in := `{"id":"c","model":"x","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"` + oa + `"}]}`
		out, _, _, err := OpenAIResponseToAnthropic([]byte(in))
		if err != nil || !strings.Contains(string(out), `"stop_reason":"`+an+`"`) {
			t.Errorf("%s: %s %v", oa, out, err)
		}
		s := NewToAnthropicStream()
		got := s.Event(Event{Data: []byte(`{"id":"c","model":"x","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"` + oa + `"}]}`)})
		got = append(got, s.Event(Event{Data: []byte("[DONE]")})...)
		if !strings.Contains(string(got), `"stop_reason":"`+an+`"`) {
			t.Errorf("stream %s: %s", oa, got)
		}
	}
}

// streamFixture is a txtar-like file: header lines "key: value", then
// "-- in --" (the backend's raw stream) and "-- want --" (the client's).
type streamFixture struct {
	client       string
	includeUsage bool
	in, want     []byte
	failed       bool
	adjusted     string
}

func readStream(t *testing.T, f string) streamFixture {
	t.Helper()
	raw, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	head, rest, _ := bytes.Cut(raw, []byte("-- in --\n"))
	in, want, _ := bytes.Cut(rest, []byte("-- want --\n"))
	fx := streamFixture{in: in, want: want}
	for _, line := range strings.Split(string(head), "\n") {
		k, v, _ := strings.Cut(line, ": ")
		switch k {
		case "client":
			fx.client = v
		case "include_usage":
			fx.includeUsage = v == "true"
		case "failed":
			fx.failed = v == "true"
		case "adjusted":
			fx.adjusted = v
		}
	}
	return fx
}

func newStream(client string, includeUsage bool) StreamTranslator {
	if client == "openai" {
		return NewToOpenAIStream(includeUsage, fixedNow)
	}
	return NewToAnthropicStream()
}

// runStream feeds the input in pieces of size n, to show the result does not
// depend on how the bytes arrive.
func runStream(st StreamTranslator, in []byte, n int) []byte {
	var p Parser
	var out []byte
	for len(in) > 0 {
		k := min(n, len(in))
		for _, ev := range p.Feed(in[:k]) {
			out = append(out, st.Event(ev)...)
		}
		in = in[k:]
	}
	for _, ev := range p.Close() {
		out = append(out, st.Event(ev)...)
	}
	return append(out, st.Finish()...)
}

// sameStream compares two streams event by event: same names, same comment
// lines, JSON data equal by meaning.
func sameStream(t *testing.T, got, want []byte) bool {
	t.Helper()
	var pg, pw Parser
	ge, we := append(pg.Feed(got), pg.Close()...), append(pw.Feed(want), pw.Close()...)
	if len(ge) != len(we) {
		return false
	}
	for i := range ge {
		if ge[i].Name != we[i].Name || ge[i].Comment != we[i].Comment {
			return false
		}
		if json.Valid(we[i].Data) && json.Valid(ge[i].Data) {
			if !sameJSON(t, ge[i].Data, we[i].Data) {
				return false
			}
		} else if !bytes.Equal(ge[i].Data, we[i].Data) {
			return false
		}
	}
	return true
}

func TestStreamFixtures(t *testing.T) {
	for _, f := range files(t, "streams/*.txt") {
		t.Run(filepath.Base(f), func(t *testing.T) {
			fx := readStream(t, f)
			st := newStream(fx.client, fx.includeUsage)
			got := runStream(st, fx.in, 1<<20)
			if *update {
				raw, _ := os.ReadFile(f)
				head, _, _ := bytes.Cut(raw, []byte("-- want --\n"))
				os.WriteFile(f, append(append(head, "-- want --\n"...), got...), 0o644)
				return
			}
			if !sameStream(t, got, fx.want) {
				t.Errorf("stream:\n got:\n%s\nwant:\n%s", got, fx.want)
			}
			if st.Failed() != fx.failed {
				t.Errorf("failed = %v, want %v", st.Failed(), fx.failed)
			}
			if a := strings.Join(st.Adjusted(), ","); a != fx.adjusted {
				t.Errorf("adjusted %q, want %q", a, fx.adjusted)
			}
			// Byte-at-a-time and odd-sized feeding give the same stream.
			for _, n := range []int{1, 7} {
				if again := runStream(newStream(fx.client, fx.includeUsage), fx.in, n); !sameStream(t, again, got) {
					t.Errorf("feeding %d bytes at a time changed the stream", n)
				}
			}
		})
	}
}

// TestRoundTrip sends each request fixture there and back and checks the
// meaning survives: the result, translated forward again, equals the first
// translation.
func TestRoundTrip(t *testing.T) {
	for _, f := range files(t, "requests/*.json") {
		t.Run(filepath.Base(f), func(t *testing.T) {
			raw, _ := os.ReadFile(f)
			var fx requestFixture
			if err := json.Unmarshal(raw, &fx); err != nil {
				t.Fatal(err)
			}
			if fx.NoRoundTrip != "" {
				t.Skip(fx.NoRoundTrip)
			}
			o := fx.Options
			if o.DefaultMaxTokens == 0 {
				o.DefaultMaxTokens = 100
			}
			there, err := translateRequest(fx.Client, fx.In, "m", o)
			if err != nil {
				t.Fatal(err)
			}
			back := "anthropic"
			if fx.Client == "anthropic" {
				back = "openai"
			}
			// Sampling survives only if the way back keeps it.
			o.KeepSampling = true
			home, err := translateRequest(back, there.Body, "m", o)
			if err != nil {
				t.Fatalf("way back refused: %v\n%s", err, there.Body)
			}
			again, err := translateRequest(fx.Client, home.Body, "m", o)
			if err != nil {
				t.Fatalf("second trip refused: %v", err)
			}
			// metadata is dropped on purpose toward OpenAI-style backends.
			if !sameJSON(t, withoutKey(again.Body, "metadata"), withoutKey(there.Body, "metadata")) {
				t.Errorf("meaning changed:\nfirst  %s\nsecond %s", there.Body, again.Body)
			}
		})
	}
}

func TestSSEParser(t *testing.T) {
	var p Parser
	evs := p.Feed([]byte("event: a\r\ndata: 1\r\ndata: 2\r\n\r\n: hi\n\ndata: x"))
	evs = append(evs, p.Close()...)
	if len(evs) != 3 || evs[0].Name != "a" || string(evs[0].Data) != "1\n2" || !evs[1].Comment || string(evs[2].Data) != "x" {
		t.Errorf("%+v", evs)
	}
	q := Parser{Max: 10}
	q.Feed([]byte("data: " + strings.Repeat("z", 20)))
	if q.Err != ErrEventTooLarge || q.Feed([]byte("\n\n")) != nil || q.Close() != nil {
		t.Error("size limit not enforced")
	}
}

func TestErrorsReshaped(t *testing.T) {
	oa := ErrorToOpenAI(429, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`))
	if !sameJSON(t, oa, []byte(`{"error":{"message":"slow down","type":"rate_limit_error","code":"rate_limit_exceeded"}}`)) {
		t.Errorf("%s", oa)
	}
	an := ErrorToAnthropic(400, []byte(`{"error":{"message":"bad tool","type":"invalid_request_error"}}`), "req1")
	if !sameJSON(t, an, []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad tool"},"request_id":"req1"}`)) {
		t.Errorf("%s", an)
	}
	for status, body := range map[int]string{500: `{"error":"model not loaded"}`, 503: "upstream down", 502: ""} {
		out := ErrorToAnthropic(status, []byte(body), "r")
		var v struct {
			Error struct{ Type, Message string }
		}
		json.Unmarshal(out, &v)
		if v.Error.Message == "" || v.Error.Type == "" {
			t.Errorf("%d: %s", status, out)
		}
	}
	if !strings.Contains(string(ErrorToOpenAI(529, []byte(`{"message":"busy"}`))), `"busy"`) {
		t.Error("top-level message lost")
	}
}

func TestEstimate(t *testing.T) {
	small := EstimateTokens([]byte(`{"model":"m","messages":[{"role":"user","content":"hello there"}]}`))
	big := EstimateTokens([]byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("word ", 4000) + `"}]}`))
	img := EstimateTokens([]byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + strings.Repeat("A", 400000) + `"}}]}]}`))
	if small < 1 || small > 40 || big < 4000 || big > 6000 || img > 5000 {
		t.Errorf("estimates %d %d %d", small, big, img)
	}
	if EstimateTokens([]byte("not json")) != 2 {
		t.Error("non-JSON estimate")
	}
}

func TestBadResponses(t *testing.T) {
	for _, in := range []string{`[]`, `{"type":"other"}`, `nope`} {
		if _, _, _, err := AnthropicResponseToOpenAI([]byte(in), fixedNow); err != ErrBadResponse {
			t.Errorf("anthropic %s: %v", in, err)
		}
	}
	for _, in := range []string{`{"choices":[]}`, `x`, `{"choices":[{"message":{"tool_calls":[{"function":{"name":"f","arguments":"{nope"}}]}}]}`} {
		if _, _, _, err := OpenAIResponseToAnthropic([]byte(in)); err != ErrBadResponse {
			t.Errorf("openai %s: %v", in, err)
		}
	}
}

func TestMergeAdjusted(t *testing.T) {
	if got := MergeAdjusted([]string{"top_k", "seed"}, nil, []string{"seed", "made-up"}); !reflect.DeepEqual(got, []string{"seed", "top_k", "unknown_field"}) {
		t.Errorf("%v", got)
	}
	if MergeAdjusted() != nil {
		t.Error("empty merge")
	}
}

func TestToolReorderBound(t *testing.T) {
	t.Parallel()
	chunk := func(idx int, name, args string) Event {
		fn := map[string]any{"arguments": args}
		if name != "" {
			fn["name"] = name
		}
		b, _ := json.Marshal(map[string]any{"id": "x", "model": "m", "choices": []any{map[string]any{"index": 0,
			"delta": map[string]any{"tool_calls": []any{map[string]any{"index": idx, "function": fn}}}}}})
		return Event{Data: b}
	}
	s := NewToAnthropicStream()
	s.MaxToolBuffer = 16
	s.Event(chunk(0, "a", "{"))
	s.Event(chunk(1, "b", "{\"k\":\""))
	out := s.Event(chunk(1, "", strings.Repeat("z", 20)))
	if !s.Failed() || !strings.Contains(string(out), "reorder buffer") {
		t.Errorf("over the bound: failed=%v %s", s.Failed(), out)
	}
	// Arguments for a call whose block text has already closed cannot be sent.
	s = NewToAnthropicStream()
	s.Event(chunk(0, "a", "{"))
	s.Event(Event{Data: []byte(`{"choices":[{"index":0,"delta":{"content":"hi"}}]}`)})
	out = s.Event(chunk(0, "", "}"))
	if !s.Failed() || !strings.Contains(string(out), "after its block had ended") {
		t.Errorf("late arguments: %s", out)
	}
	var j jsonEnd
	for _, part := range []string{` {"a":"}\"`, `]","b":[1,{}]`, `}`} {
		if j.complete() {
			t.Fatal("complete too early")
		}
		j.feed(part)
	}
	if !j.complete() {
		t.Error("not complete")
	}
	j.feed("{")
	if j.complete() {
		t.Error("a second value should spoil it")
	}
	var bare jsonEnd
	if bare.feed("12"); bare.complete() {
		t.Error("a bare number is not an object")
	}
}

func TestEstimateAllocationBounded(t *testing.T) {
	// A body packed with image-shaped objects must not cost memory per image.
	unit := `{"type":"base64","data":0},`
	body := []byte(`{"messages":[` + strings.Repeat(unit, (1<<20)/len(unit)) + `{}]}`)
	images := int64((1 << 20) / len(unit))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	n := EstimateTokens(body)
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > uint64(len(body)) {
		t.Errorf("estimate allocated %d bytes for a %d-byte body", got, len(body))
	}
	if n < images*imageTokens {
		t.Errorf("estimate %d does not count %d images", n, images)
	}
	// Deep nesting falls back to the raw size rather than growing a stack.
	deep := []byte(strings.Repeat("[", 10000) + strings.Repeat("]", 10000))
	if EstimateTokens(deep) != int64(len(deep)+3)/4 {
		t.Error("deep body not estimated from its size")
	}
	two := `{"a":[{"type":"base64","data":"` + strings.Repeat("Q", 8000) + `"},{"type":"base64","data":"x\"y"}]}`
	if got := EstimateTokens([]byte(two)); got < 2*imageTokens || got > 2*imageTokens+20 {
		t.Errorf("two images: %d", got)
	}
}

func withoutKey(b []byte, k string) []byte {
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return b
	}
	delete(m, k)
	out, _ := json.Marshal(m)
	return out
}

func TestDropEffort(t *testing.T) {
	t.Parallel()
	in := []byte(`{"model":"x","max_tokens":5,"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`)
	r, err := AnthropicToOpenAI(in, "m", Options{DropEffort: true})
	if err != nil || strings.Contains(string(r.Body), "reasoning_effort") || !slices.Contains(r.Adjusted, "output_config.effort") {
		t.Errorf("drop: %s %v %v", r.Body, r.Adjusted, err)
	}
	r, _ = AnthropicToOpenAI(in, "m", Options{})
	if !strings.Contains(string(r.Body), `"reasoning_effort":"high"`) {
		t.Errorf("send: %s", r.Body)
	}
}
