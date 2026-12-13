package agent

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The coordinator refusing the certificate is told apart from the
// coordinator being out of reach, and an expired certificate from a
// revoked machine.
func TestRefusalIsToldApartFromUnreachable(t *testing.T) {
	a := &Agent{cert: &tls.Certificate{Leaf: &x509.Certificate{NotAfter: time.Now().Add(time.Hour)}}}
	alert := func(s string) error {
		return &url.Error{Op: "Post", URL: "https://c/pool/v1/heartbeat", Err: &net.OpError{Op: "remote error", Err: errors.New(s)}}
	}
	for _, err := range []error{alert("tls: bad certificate"), alert("tls: revoked certificate"), fmt.Errorf("beat: %w", statusError{403}), statusError{401}} {
		r, ok := a.refusal(err)
		if !ok || r.Expired || !errors.Is(r, ErrRefused) || !strings.Contains(r.Error(), "revoked") {
			t.Errorf("%v: refusal=%v %+v", err, ok, r)
		}
	}
	for _, err := range []error{
		&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, io.ErrUnexpectedEOF, statusError{502}, statusError{500},
		alert("tls: internal error"), errors.New("context deadline exceeded"),
	} {
		if _, ok := a.refusal(err); ok {
			t.Errorf("%v taken as a refusal", err)
		}
	}
	a.cert.Leaf.NotAfter = time.Now().Add(-time.Minute)
	r, ok := a.refusal(alert("tls: bad certificate"))
	if !ok || !r.Expired || !strings.Contains(r.Error(), "expired") {
		t.Errorf("expired certificate: %v %+v", ok, r)
	}
}
