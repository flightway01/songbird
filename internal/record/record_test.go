package record

import (
	"bytes"
	"context"
	"encoding/json"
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
