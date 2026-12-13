package gateway

import (
	"errors"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/record"
)

// With on_record_failure: refuse, a full disk turns new requests into 503s
// in each protocol and readyz into not ready, logged once; freeing space
// brings the gateway back without a restart.
func TestRecordFailureRefuse(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil, Handlers{})
	h.recs.setFault(func() error { return syscall.ENOSPC })
	// This request is served (the failure is not known yet); its record fails.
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
	if n := strings.Count(h.logs.String(), "cannot write the route record"); n != 1 {
		t.Errorf("failure logged %d times, want once:\n%s", n, h.logs.String())
	}
	// Space comes back: the next refused request's record succeeds, and
	// after that requests are served again.
	h.recs.setFault(nil)
	h.do("GET", "/v1/models", "", h.bearer()...)
	if r := h.do("GET", "/v1/models", "", h.bearer()...); r.status != 200 {
		t.Errorf("after recovery: %d", r.status)
	}
	if r := h.do("GET", "/readyz", ""); r.status != 200 {
		t.Errorf("readyz after recovery: %d", r.status)
	}
	if !strings.Contains(h.logs.String(), "route record is writable again") || !strings.Contains(h.logs.String(), `"unrecorded_requests":5`) {
		t.Errorf("recovery log:\n%s", h.logs.String())
	}
	recs := h.records(2)
	if recs[0]["error_class"] != record.ErrRecordUnavailable || recs[0]["status"] != float64(503) {
		t.Errorf("refused request's record: %v", recs[0])
	}
}

// A stalled disk: a write never blocks a request for longer than the write
// timeout, and the gateway refuses while the write is stuck.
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
	close(release)
	h.recs.setFault(nil)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if ok, _ := h.srv.records.Healthy(); ok || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if r := h.do("GET", "/v1/models", "", h.bearer()...); r.status != 200 {
		t.Errorf("after the stall cleared: %d", r.status)
	}
}

// With continue, requests are served and the count of unrecorded ones is
// logged when the record recovers.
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
	h.do("GET", "/v1/models", "", h.bearer()...)
	logs := h.logs.String()
	if strings.Count(logs, "cannot write the route record") != 1 || !strings.Contains(logs, `"unrecorded_requests":4`) {
		t.Errorf("logs:\n%s", logs)
	}
}
