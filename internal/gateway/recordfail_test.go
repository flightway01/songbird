package gateway

import (
	"errors"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/record"
)

// waitReady polls /readyz, sending nothing else, until it says ready.
func (h *harness) waitReady(within time.Duration) {
	h.t.Helper()
	deadline := time.Now().Add(within)
	for h.do("GET", "/readyz", "").status != 200 {
		if time.Now().After(deadline) {
			h.t.Fatalf("not ready within %v; logs:\n%s", within, h.logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// With on_record_failure: refuse, a full disk turns new requests into 503s
// in each protocol and readyz into not ready, logged once. Freeing space
// brings the gateway back with no traffic at all, and every record, served
// or refused, is written in order.
func TestRecordFailureRefuse(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil, Handlers{})
	h.recs.setFault(func() error { return syscall.ENOSPC })
	// Served: the failure is not known until its record is attempted.
	if r := h.do("GET", "/v1/models", "", h.bearer()...); r.status != 200 {
		t.Fatalf("first: %d", r.status)
	}
	for range 3 {
		r := h.do("GET", "/v1/models", "", h.bearer()...)
		if r.status != 503 || r.json(t)["error"] == nil {
			t.Errorf("openai while failing: %d %s", r.status, r.body)
		}
	}
	r := h.do("POST", "/v1/messages", "{}", h.bearer()...)
	if r.status != 503 || r.json(t)["type"] != "error" {
		t.Errorf("anthropic while failing: %d %s", r.status, r.body)
	}
	if r := h.do("GET", "/readyz", ""); r.status != 503 {
		t.Errorf("readyz while failing: %d", r.status)
	}
	if r := h.do("GET", "/healthz", ""); r.status != 200 {
		t.Errorf("healthz: %d", r.status)
	}
	h.recs.setFault(nil)
	h.waitReady(5 * time.Second)
	if r := h.do("GET", "/v1/models", "", h.bearer()...); r.status != 200 {
		t.Errorf("after recovery: %d", r.status)
	}
	recs := h.records(6)
	if len(recs) != 6 || recs[0]["status"] != float64(200) || recs[5]["status"] != float64(200) {
		t.Fatalf("records: %v", recs)
	}
	for _, rec := range recs[1:5] {
		if rec["status"] != float64(503) || rec["error_class"] != record.ErrRecordUnavailable {
			t.Errorf("refused request's record: %v", rec)
		}
	}
	logs := h.logs.String()
	if strings.Count(logs, "cannot write the route record") != 1 || !strings.Contains(logs, `"written_late":5,"lost":0`) {
		t.Errorf("logs:\n%s", logs)
	}
}

// Many requests failing at the same moment produce one ERROR line and no
// "still failing" line.
func TestRecordFailureLoggedOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(c *config.Config) { c.Log.OnRecordFailure = config.RecordContinue }, Handlers{})
	h.recs.setFault(func() error { return errors.New("disk gone") })
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() { defer wg.Done(); h.do("GET", "/v1/models", "", h.bearer()...) }()
	}
	wg.Wait()
	logs := h.logs.String()
	if strings.Count(logs, "cannot write the route record") != 1 || strings.Contains(logs, "still cannot") {
		t.Errorf("logs:\n%s", logs)
	}
}

// A stalled disk: a request is held at most the write timeout, the gateway
// refuses while the backlog is not empty, and is ready again on its own once
// the stall clears.
func TestRecordStallBounded(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil, Handlers{})
	h.srv.records.Timeout = 100 * time.Millisecond
	release := make(chan struct{})
	h.recs.setFault(func() error { <-release; return nil })
	start := time.Now()
	if r := h.do("GET", "/v1/models", "", h.bearer()...); r.status != 200 {
		t.Fatalf("first: %d", r.status)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("a stalled record write held the request for %v", el)
	}
	start = time.Now()
	if r := h.do("GET", "/v1/models", "", h.bearer()...); r.status != 503 || time.Since(start) > time.Second {
		t.Errorf("while stalled: %d after %v", r.status, time.Since(start))
	}
	h.recs.setFault(nil)
	close(release)
	h.waitReady(3 * time.Second)
	if recs := h.records(2); len(recs) != 2 || recs[1]["status"] != float64(503) {
		t.Errorf("records: %v", recs)
	}
}

// With continue, requests are served while failing, and their records are
// written late when the destination recovers, with no further traffic.
func TestRecordFailureContinue(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(c *config.Config) { c.Log.OnRecordFailure = config.RecordContinue }, Handlers{})
	h.recs.setFault(func() error { return errors.New("disk gone") })
	for range 4 {
		if r := h.do("GET", "/v1/models", "", h.bearer()...); r.status != 200 {
			t.Errorf("continue: %d", r.status)
		}
	}
	if r := h.do("GET", "/readyz", ""); r.status != 200 {
		t.Errorf("readyz with continue: %d", r.status)
	}
	h.recs.setFault(nil)
	if recs := h.records(4); len(recs) != 4 {
		t.Errorf("%d records written late, want 4", len(recs))
	}
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(h.logs.String(), `"written_late":4`) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	logs := h.logs.String()
	if strings.Count(logs, "cannot write the route record") != 1 || !strings.Contains(logs, `"written_late":4,"lost":0`) {
		t.Errorf("logs:\n%s", logs)
	}
}
