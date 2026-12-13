package gateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
)

// serve starts h.srv on a fresh loopback listener and returns its URL, a
// cancel function and a channel with Serve's result.
func serve(t *testing.T, h *harness, scheme string) (string, context.CancelFunc, chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- h.srv.Serve(ctx, ln) }()
	t.Cleanup(cancel)
	return scheme + "://" + ln.Addr().String(), cancel, errc
}

func TestGracefulDrain(t *testing.T) {
	t.Parallel()
	b := newBlocker()
	h := newHarness(t, func(c *config.Config) { c.Server.ShutdownGrace = config.Duration(10 * time.Second) },
		Handlers{ChatCompletions: b})
	url, cancel, errc := serve(t, h, "http")

	type result struct {
		status int
		body   string
		err    error
	}
	inflight := make(chan result, 1)
	go func() {
		req, _ := http.NewRequest("POST", url+"/v1/chat/completions", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+h.key)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			inflight <- result{err: err}
			return
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		inflight <- result{status: res.StatusCode, body: string(body)}
	}()
	<-b.arrived
	cancel()

	// New connections are refused once shutdown starts.
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", strings.TrimPrefix(url, "http://"), 200*time.Millisecond)
		if err != nil {
			break
		}
		c.Close()
		if time.Now().After(deadline) {
			t.Fatal("listener still accepting after shutdown began")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-errc:
		t.Fatalf("Serve returned before the in-flight request finished: %v", err)
	default:
	}

	close(b.release)
	r := <-inflight
	if r.err != nil || r.status != 200 || r.body != `{"ok":true}` {
		t.Errorf("in-flight request: %+v", r)
	}
	if err := <-errc; err != nil {
		t.Errorf("Serve: %v", err)
	}
	logs := h.logs.String()
	if !strings.Contains(logs, "songbird gateway listening") || !strings.Contains(logs, "all requests drained") {
		t.Errorf("logs: %s", logs)
	}
	if rec := h.records(1)[0]; rec["status"] != float64(200) {
		t.Errorf("record: %v", rec)
	}
}

func TestGraceExpires(t *testing.T) {
	t.Parallel()
	b := newBlocker()
	h := newHarness(t, func(c *config.Config) { c.Server.ShutdownGrace = config.Duration(100 * time.Millisecond) },
		Handlers{ChatCompletions: b})
	url, cancel, errc := serve(t, h, "http")
	go func() {
		req, _ := http.NewRequest("POST", url+"/v1/chat/completions", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+h.key)
		if res, err := http.DefaultClient.Do(req); err == nil {
			res.Body.Close()
		}
	}()
	<-b.arrived
	start := time.Now()
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the grace period")
	}
	if el := time.Since(start); el < 100*time.Millisecond {
		t.Errorf("returned after %v, before the grace period", el)
	}
	if !strings.Contains(h.logs.String(), "grace expired") {
		t.Error("forced close not logged")
	}
	// The cut-off request is still recorded once.
	if rec := h.records(1)[0]; rec["error_class"] != "client_closed" {
		t.Errorf("record: %v", rec)
	}
}

// selfSigned writes a throwaway certificate and key, generated at run time.
func selfSigned(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	return certFile, keyFile
}

func TestTLS(t *testing.T) {
	t.Parallel()
	cert, key := selfSigned(t)
	h := newHarness(t, func(c *config.Config) {
		c.Server.TLS = config.TLS{CertFile: cert, KeyFile: key}
	}, Handlers{})
	url, cancel, errc := serve(t, h, "https")
	client := func(maxVer uint16) *http.Client {
		return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, // a throwaway self-signed certificate
			MaxVersion:         maxVer,
		}}}
	}
	var res *http.Response
	var err error
	for range 50 { // the listener is ready at once; the loop only guards slow machines
		if res, err = client(0).Get(url + "/healthz"); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || res.TLS == nil {
		t.Errorf("https healthz: %d", res.StatusCode)
	}
	if _, err := client(tls.VersionTLS11).Get(url + "/healthz"); err == nil {
		t.Error("TLS 1.1 accepted")
	}
	cancel()
	<-errc

	// A missing certificate is an error at start.
	h2 := newHarness(t, func(c *config.Config) {
		c.Server.TLS = config.TLS{CertFile: cert + ".missing", KeyFile: key}
	}, Handlers{})
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	if err := h2.srv.Serve(context.Background(), ln); err == nil || !strings.Contains(err.Error(), "TLS") {
		t.Errorf("missing cert: %v", err)
	}
}

func TestRun(t *testing.T) {
	t.Parallel()
	// A configured credential that is missing stops the start, naming the backend.
	noCred := testCfg(t, func(c *config.Config) { c.Backends[1].CredentialEnv = "SONGBIRD_TEST_UNSET_VARIABLE" })
	if err := Run(context.Background(), noCred, NewLogger(io.Discard, "info", "json")); err == nil ||
		!strings.Contains(err.Error(), `backend "frontier"`) {
		t.Errorf("missing credential: %v", err)
	}
	credFile := filepath.Join(t.TempDir(), "cred")
	os.WriteFile(credFile, []byte("not-a-real-credential\n"), 0o600)
	cfg := testCfg(t, func(c *config.Config) {
		c.Server.Listen = "127.0.0.1:0"
		c.Log.RouteRecord = filepath.Join(t.TempDir(), "route.jsonl")
		c.Backends[1].CredentialEnv, c.Backends[1].CredentialFile = "", credFile
	})
	ctx, cancel := context.WithCancel(context.Background())
	logs := &syncBuffer{}
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg, NewLogger(logs, "info", "text")) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "listening") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "backends=2") || !strings.Contains(logs.String(), "tls=false") {
		t.Errorf("startup line: %s", logs)
	}

	bad := testCfg(t, nil)
	bad.Backends = bad.Backends[:1]
	bad.Server.Listen = "256.0.0.1:1"
	if err := Run(context.Background(), bad, NewLogger(io.Discard, "info", "json")); err == nil {
		t.Error("Run on an impossible address succeeded")
	}
	if l := NewLogger(io.Discard, "nonsense", "json"); l == nil {
		t.Error("NewLogger")
	}
}
