package translate

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The seed corpora are the fixtures themselves, so every case in testdata
// also runs as a fuzz seed in an ordinary test run.

func seedRequests(f *testing.F, client string) {
	m, _ := filepath.Glob("testdata/requests/*.json")
	for _, name := range m {
		raw, _ := os.ReadFile(name)
		var fx requestFixture
		if json.Unmarshal(raw, &fx) == nil && fx.Client == client {
			f.Add([]byte(fx.In))
		}
	}
	raw, _ := os.ReadFile("testdata/refusals_" + client + ".json")
	var list []refusalFixture
	json.Unmarshal(raw, &list)
	for _, fx := range list {
		f.Add([]byte(fx.Body))
	}
}

func seedStreams(f *testing.F, client string) {
	m, _ := filepath.Glob("testdata/streams/*.txt")
	for _, name := range m {
		raw, _ := os.ReadFile(name)
		if bytes.Contains(raw, []byte("client: "+client+"\n")) {
			_, rest, _ := bytes.Cut(raw, []byte("-- in --\n"))
			in, _, _ := bytes.Cut(rest, []byte("-- want --\n"))
			f.Add(in)
		}
	}
}

// checkRequest: a request either translates to one JSON object or is
// refused with a named field; nothing else, and never a panic.
func checkRequest(t *testing.T, r *Request, err error) {
	if err != nil {
		if ref, ok := IsRefusal(err); !ok || ref.Field == "" {
			t.Fatalf("error that is not a refusal: %v", err)
		}
		return
	}
	if _, derr := decodeObject(r.Body); derr != nil {
		t.Fatalf("output is not a JSON object: %s", r.Body)
	}
}

func FuzzOpenAIToAnthropic(f *testing.F) {
	seedRequests(f, "openai")
	f.Fuzz(func(t *testing.T, body []byte) {
		r, err := OpenAIToAnthropic(body, "m", Options{DefaultMaxTokens: 10})
		checkRequest(t, r, err)
	})
}

func FuzzAnthropicToOpenAI(f *testing.F) {
	seedRequests(f, "anthropic")
	f.Fuzz(func(t *testing.T, body []byte) {
		r, err := AnthropicToOpenAI(body, "m", Options{StreamUsage: true})
		checkRequest(t, r, err)
	})
}

// checkStream: every frame the client gets parses, and every data payload
// is JSON except the closing [DONE].
func checkStream(t *testing.T, out []byte) {
	var p Parser
	for _, ev := range append(p.Feed(out), p.Close()...) {
		if ev.Comment || string(ev.Data) == "[DONE]" {
			continue
		}
		if !json.Valid(ev.Data) {
			t.Fatalf("frame is not JSON: %q", ev.Data)
		}
	}
	if p.Err != nil {
		t.Fatal(p.Err)
	}
}

func FuzzStreamToOpenAI(f *testing.F) {
	seedStreams(f, "openai")
	f.Fuzz(func(t *testing.T, in []byte) {
		st := NewToOpenAIStream(true, fixedNow)
		out := runStream(st, in, 5)
		checkStream(t, out)
		if !st.Failed() && !bytes.HasSuffix(out, []byte("data: [DONE]\n\n")) {
			t.Fatalf("stream neither failed nor ended with [DONE]: %q", out)
		}
	})
}

func FuzzStreamToAnthropic(f *testing.F) {
	seedStreams(f, "anthropic")
	f.Fuzz(func(t *testing.T, in []byte) {
		st := NewToAnthropicStream()
		out := runStream(st, in, 5)
		checkStream(t, out)
		if !st.Failed() && !bytes.HasSuffix(out, []byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")) {
			t.Fatalf("stream neither failed nor ended with message_stop: %q", out)
		}
	})
}

func FuzzParser(f *testing.F) {
	seedStreams(f, "openai")
	seedStreams(f, "anthropic")
	f.Fuzz(func(t *testing.T, in []byte) {
		// Splitting the input anywhere gives the same events.
		var a, b Parser
		whole := append(a.Feed(in), a.Close()...)
		var parts []Event
		for i := 0; i < len(in); i += 3 {
			parts = append(parts, b.Feed(in[i:min(i+3, len(in))])...)
		}
		parts = append(parts, b.Close()...)
		if len(whole) != len(parts) {
			t.Fatalf("%d events whole, %d split", len(whole), len(parts))
		}
		for i := range whole {
			if whole[i].Name != parts[i].Name || !bytes.Equal(whole[i].Data, parts[i].Data) || whole[i].Comment != parts[i].Comment {
				t.Fatalf("event %d differs", i)
			}
		}
	})
}

func FuzzResponses(f *testing.F) {
	m, _ := filepath.Glob("testdata/responses/*.json")
	for _, name := range m {
		raw, _ := os.ReadFile(name)
		var fx responseFixture
		if json.Unmarshal(raw, &fx) == nil {
			f.Add([]byte(fx.In))
		}
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		for _, fn := range []func() ([]byte, Usage, []string, error){
			func() ([]byte, Usage, []string, error) { return AnthropicResponseToOpenAI(in, fixedNow) },
			func() ([]byte, Usage, []string, error) { return OpenAIResponseToAnthropic(in) },
		} {
			out, _, _, err := fn()
			if err == nil && !json.Valid(out) {
				t.Fatalf("output is not JSON: %s", out)
			}
		}
		if !json.Valid(ErrorToOpenAI(500, in)) || !json.Valid(ErrorToAnthropic(500, in, "r")) {
			t.Fatal("error reshaping produced invalid JSON")
		}
	})
}
