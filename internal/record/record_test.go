package record

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// The record must have no field that could carry content. This test pins the
// field set: adding a field means looking at this list on purpose.
func TestRecordHasNoContentFields(t *testing.T) {
	t.Parallel()
	allowed := map[string]bool{
		"time": true, "request_id": true, "key_id": true, "team": true, "protocol": true, "method": true,
		"endpoint": true, "path": true, "streaming": true, "model_asked": true, "repo": true, "task": true, "rule": true,
		"backend": true, "backend_kind": true, "where": true, "model": true, "reason": true, "fell_back_from": true,
		"machine": true, // pool machine id, issued by the coordinator
		"status":  true, "backend_status": true, "first_byte_ms": true, "total_ms": true, "tokens_in": true,
		"tokens_out": true, "tokens_cache_read": true, "tokens_cache_write": true,
		"relay_mode": true, "adjusted": true, "bytes_in": true, "bytes_out": true, "error_class": true,
	}
	typ := reflect.TypeFor[Record]()
	for i := range typ.NumField() {
		f := typ.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if !allowed[name] {
			t.Errorf("unexpected record field %s (%q)", f.Name, name)
		}
		for _, bad := range []string{"prompt", "content", "message", "body", "completion", "secret", "credential", "header", "argument"} {
			if strings.Contains(strings.ToLower(name), bad) {
				t.Errorf("field %q looks like content", name)
			}
		}
	}
	if typ.NumField() != len(allowed) {
		t.Errorf("record has %d fields, allow-list has %d", typ.NumField(), len(allowed))
	}
}

func TestContextAndSetError(t *testing.T) {
	t.Parallel()
	r := &Record{RequestID: "x"}
	ctx := NewContext(context.Background(), r)
	if From(ctx) != r {
		t.Error("From did not return the record")
	}
	if From(context.Background()) == nil {
		t.Error("From without a record returned nil")
	}
	r.SetError("a")
	r.SetError("b")
	if r.ErrorClass != "a" {
		t.Errorf("SetError overwrote: %q", r.ErrorClass)
	}
}

func TestClip(t *testing.T) {
	t.Parallel()
	if Clip("short") != "short" {
		t.Error("clipped a short value")
	}
	long := strings.Repeat("é", MaxField) // two bytes each
	got := Clip(long)
	if len(got) > MaxField || !strings.HasPrefix(long, got) || len(got) != MaxField {
		t.Errorf("Clip len = %d", len(got))
	}
	odd := "a" + strings.Repeat("é", MaxField)
	if got := Clip(odd); len(got) != MaxField-1 {
		t.Errorf("Clip did not stop at a rune boundary: %d", len(got))
	}
}

func TestWriterLinesAndConcurrency(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	w := NewWriter(&buf)
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.Write(&Record{RequestID: strings.Repeat("r", i+1), Time: time.Now()})
		}()
	}
	wg.Wait()
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 50 {
		t.Fatalf("lines = %d", len(lines))
	}
	for _, l := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("bad line %q: %v", l, err)
		}
		if _, ok := m["tokens_in"]; ok {
			t.Error("unknown tokens should be omitted, not zero")
		}
	}
	if err := w.Close(); err != nil {
		t.Error(err)
	}
}

func TestOpenFile(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "route.jsonl")
	for range 2 {
		w, err := Open(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Write(&Record{RequestID: "a"}); err != nil {
			t.Fatal(err)
		}
		w.Close()
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o", fi.Mode().Perm())
	}
	b, _ := os.ReadFile(p)
	if strings.Count(string(b), "\n") != 2 {
		t.Errorf("file not appended: %q", b)
	}
	if w, err := Open("stdout"); err != nil || w.Close() != nil {
		t.Error("stdout writer")
	}
	if _, err := Open(filepath.Join(p, "x")); err == nil {
		t.Error("opened a path under a file")
	}
}

// faultWriter fails, writes half, or stalls on demand.
type faultWriter struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	mode  string // "", "fail", "half", "stall"
	stall chan struct{}
}

func (f *faultWriter) Write(p []byte) (int, error) {
	f.mu.Lock()
	mode, stall := f.mode, f.stall
	f.mu.Unlock()
	switch mode {
	case "fail":
		return 0, errors.New("no space")
	case "half":
		f.mu.Lock()
		f.buf.Write(p[:len(p)/2])
		f.mu.Unlock()
		return len(p) / 2, errors.New("no space")
	case "stall":
		<-stall
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buf.Write(p)
}

func (f *faultWriter) set(mode string) { f.mu.Lock(); f.mode = mode; f.mu.Unlock() }

func TestWriterBoundedAndRecovers(t *testing.T) {
	t.Parallel()
	fw := &faultWriter{stall: make(chan struct{})}
	w := NewWriter(fw)
	w.Timeout = 50 * time.Millisecond
	if err := w.Write(&Record{RequestID: "a"}); err != nil {
		t.Fatal(err)
	}
	fw.set("fail")
	if err := w.Write(&Record{RequestID: "b"}); err == nil {
		t.Error("failing write reported success")
	}
	if ok, err := w.Healthy(); ok || err == nil {
		t.Error("healthy after a failed write")
	}
	// A half-written line is ended before the next record.
	fw.set("half")
	w.Write(&Record{RequestID: "c"})
	fw.set("")
	if err := w.Write(&Record{RequestID: "d"}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := w.Healthy(); !ok {
		t.Error("not healthy after recovery")
	}
	lines := strings.Split(strings.TrimSpace(fw.buf.String()), "\n")
	var last map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil || last["request_id"] != "d" {
		t.Errorf("record after a torn line is not on its own line: %q", fw.buf.String())
	}
	// A stall: each write returns within the timeout, others fail fast.
	fw.set("stall")
	start := time.Now()
	if err := w.Write(&Record{RequestID: "e"}); !errors.Is(err, ErrStalled) {
		t.Errorf("stalled write: %v", err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() { defer wg.Done(); w.Write(&Record{RequestID: "f"}) }()
	}
	wg.Wait()
	if el := time.Since(start); el > time.Second {
		t.Errorf("writes piled up behind a stall: %v", el)
	}
	fw.set("")
	close(fw.stall)
	deadline := time.Now().Add(2 * time.Second)
	for ok, _ := w.Healthy(); !ok && time.Now().Before(deadline); ok, _ = w.Healthy() {
		time.Sleep(5 * time.Millisecond)
	}
	if err := w.Write(&Record{RequestID: "g"}); err != nil {
		t.Errorf("after the stall: %v", err)
	}
}
