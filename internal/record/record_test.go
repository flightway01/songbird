package record

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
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
		"table_row": true, // exact | repo_any_task | any_repo_task | any_any
		"machine":   true, // pool machine id, issued by the coordinator
		// Fixed vocabularies, a configured rule name, and a random id.
		"repo_source": true, "task_source": true, "classify_rule": true, "affinity": true, "conversation": true,
		"status": true, "backend_status": true, "first_byte_ms": true, "total_ms": true, "tokens_in": true,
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

func TestBoundedFailsFastAndRecovers(t *testing.T) {
	t.Parallel()
	fw := &faultWriter{stall: make(chan struct{})}
	w := NewBounded(fw)
	w.Timeout = 50 * time.Millisecond
	fw.set("fail")
	if _, err := w.Write([]byte("a\n")); err == nil {
		t.Error("failing write reported success")
	}
	if ok, _ := w.Healthy(); ok {
		t.Error("healthy after a failed write")
	}
	fw.set("half")
	w.Write([]byte("bbbb\n"))
	fw.set("")
	if _, err := w.Write([]byte("c\n")); err != nil {
		t.Fatal(err)
	}
	if got := fw.buf.String(); got != "bb\nc\n" {
		t.Errorf("a torn line is not ended before the next: %q", got)
	}
	fw.set("stall")
	start := time.Now()
	if _, err := w.Write([]byte("d\n")); !errors.Is(err, ErrStalled) {
		t.Errorf("stalled write: %v", err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() { defer wg.Done(); w.Write([]byte("e\n")) }()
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
	if _, err := w.Write([]byte("f\n")); err != nil {
		t.Errorf("after the stall: %v", err)
	}
}

// A write that times out goes on after Write returns; it must not read the
// caller's buffer, which the caller is free to reuse.
func TestBoundedCopiesCallerBytes(t *testing.T) {
	t.Parallel()
	fw := &faultWriter{stall: make(chan struct{}), mode: "stall"}
	w := NewBounded(fw)
	w.Timeout = 20 * time.Millisecond
	buf := []byte("first line\n")
	if _, err := w.Write(buf); !errors.Is(err, ErrStalled) {
		t.Fatalf("want a stall, got %v", err)
	}
	copy(buf, "OTHER LINE\n")
	fw.set("")
	close(fw.stall)
	deadline := time.Now().Add(2 * time.Second)
	for ok, _ := w.Healthy(); !ok && time.Now().Before(deadline); ok, _ = w.Healthy() {
		time.Sleep(5 * time.Millisecond)
	}
	fw.mu.Lock()
	got := fw.buf.String()
	fw.mu.Unlock()
	if got != "first line\n" {
		t.Errorf("written %q, want the bytes as they were when Write was called", got)
	}
}

// events collects writer events.
type events struct {
	mu sync.Mutex
	ev []Event
}

func (e *events) add(ev Event) { e.mu.Lock(); e.ev = append(e.ev, ev); e.mu.Unlock() }
func (e *events) kinds() []EventKind {
	e.mu.Lock()
	defer e.mu.Unlock()
	var k []EventKind
	for _, ev := range e.ev {
		k = append(k, ev.Kind)
	}
	return k
}
func (e *events) last() Event { e.mu.Lock(); defer e.mu.Unlock(); return e.ev[len(e.ev)-1] }

func waitHealthy(t *testing.T, w *Writer, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for ok, _ := w.Healthy(); !ok; ok, _ = w.Healthy() {
		if time.Now().After(deadline) {
			t.Fatalf("not healthy within %v", within)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func ids(t *testing.T, s string) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			continue // a torn line
		}
		out = append(out, m["request_id"].(string))
	}
	return out
}

// A stalled destination: records wait in the backlog, Write returns within
// its timeout, and once the destination takes bytes again the backlog is
// written in order and the writer is healthy, with no further writes.
func TestWriterStallThenRecoverWithoutTraffic(t *testing.T) {
	t.Parallel()
	fw := &faultWriter{stall: make(chan struct{})}
	w := NewWriter(fw)
	w.Timeout = 30 * time.Millisecond
	var ev events
	w.Notify(ev.add)
	w.Write(&Record{RequestID: "r0"})
	fw.set("stall")
	start := time.Now()
	for i := 1; i <= 50; i++ {
		if err := w.Write(&Record{RequestID: fmt.Sprintf("r%d", i)}); !errors.Is(err, ErrBacklogged) {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	if el := time.Since(start); el > time.Second {
		t.Errorf("writes waited %v behind a stall", el)
	}
	if ok, _ := w.Healthy(); ok {
		t.Error("healthy with a backlog")
	}
	fw.set("")
	close(fw.stall)
	waitHealthy(t, w, 3*time.Second)
	got := ids(t, fw.buf.String())
	if len(got) != 51 {
		t.Fatalf("%d records written, want 51", len(got))
	}
	for i, id := range got {
		if id != fmt.Sprintf("r%d", i) {
			t.Fatalf("out of order at %d: %v", i, got)
		}
	}
	if k := ev.kinds(); !slices.Equal(k, []EventKind{EventFailing, EventRecovered}) {
		t.Errorf("events %v", k)
	}
	if e := ev.last(); e.Late != 50 || e.Lost != 0 {
		t.Errorf("recovered event %+v, want 50 late and 0 lost", e)
	}
}

// A destination that returns errors (a full disk) is retried on the
// backoff, and a torn line is ended before the retried record.
func TestWriterFailThenRecover(t *testing.T) {
	t.Parallel()
	fw := &faultWriter{stall: make(chan struct{}), mode: "half"}
	w := NewWriter(fw)
	w.backoff = []time.Duration{10 * time.Millisecond}
	if err := w.Write(&Record{RequestID: "a"}); !errors.Is(err, ErrBacklogged) {
		t.Fatalf("write: %v", err)
	}
	w.Write(&Record{RequestID: "b"})
	fw.set("fail")
	time.Sleep(50 * time.Millisecond)
	fw.set("")
	waitHealthy(t, w, 2*time.Second)
	if got := ids(t, fw.buf.String()); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("records %v in %q", got, fw.buf.String())
	}
}

// A backlog that fills drops the rest and counts them.
func TestWriterBacklogOverflow(t *testing.T) {
	t.Parallel()
	fw := &faultWriter{stall: make(chan struct{}), mode: "fail"}
	w := NewWriter(fw)
	w.backoff = []time.Duration{time.Hour}
	var ev events
	w.Notify(ev.add)
	dropped := 0
	for i := range MaxBacklogRecords + 25 {
		if errors.Is(w.Write(&Record{RequestID: strconv.Itoa(i)}), ErrDropped) {
			dropped++
		}
	}
	if waiting, lost := w.Backlog(); dropped != 25 || lost != 25 || waiting != MaxBacklogRecords {
		t.Errorf("dropped %d, lost %d, waiting %d", dropped, lost, waiting)
	}
	fw.set("")
	w.CloseWithin(2 * time.Second)
	if n := len(ids(t, fw.buf.String())); n != MaxBacklogRecords {
		t.Errorf("%d written on close, want %d", n, MaxBacklogRecords)
	}
	if e := ev.last(); e.Kind != EventRecovered || e.Lost != 25 || e.Late != MaxBacklogRecords {
		t.Errorf("last event %+v", e)
	}
}

// Shutdown with a backlog that cannot be written: one bounded attempt, then
// an event saying how many are lost.
func TestWriterCloseWithBacklog(t *testing.T) {
	t.Parallel()
	fw := &faultWriter{stall: make(chan struct{}), mode: "fail"}
	w := NewWriter(fw)
	var ev events
	w.Notify(ev.add)
	for i := range 3 {
		w.Write(&Record{RequestID: strconv.Itoa(i)})
	}
	start := time.Now()
	w.CloseWithin(100 * time.Millisecond)
	if el := time.Since(start); el > time.Second {
		t.Errorf("close took %v", el)
	}
	if e := ev.last(); e.Kind != EventClosed || e.Lost != 3 {
		t.Errorf("last event %+v", e)
	}
	if err := w.Write(&Record{RequestID: "late"}); !errors.Is(err, ErrDropped) {
		t.Errorf("write after close: %v", err)
	}
}
