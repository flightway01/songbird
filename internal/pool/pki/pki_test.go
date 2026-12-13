package pki

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCAIssuesAndPins(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "ca")
	ca, err := LoadOrCreateCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, CAKeyFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v %v", fi.Mode(), err)
	}
	again, err := LoadOrCreateCA(dir)
	if err != nil || again.Pin() != ca.Pin() {
		t.Fatalf("reload changed the authority: %v", err)
	}

	key, _ := NewKey()
	csr, err := CSR(key)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_, cert, err := ca.IssueClient(csr, "m-0123456789ab", 24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if cert.Subject.CommonName != "m-0123456789ab" || cert.NotAfter.Sub(now) > 24*time.Hour+time.Second {
		t.Errorf("cert = %v %v", cert.Subject, cert.NotAfter)
	}
	if _, _, err := ca.IssueClient([]byte("junk"), "m-0123456789ab", time.Hour, now); err == nil {
		t.Error("junk request accepted")
	}

	srv, err := ca.IssueServer("songbird-coordinator", []string{"127.0.0.1", "example.internal"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPinnedChain(srv.Certificate, ca.Pin(), "songbird-coordinator"); err != nil {
		t.Errorf("good pin: %v", err)
	}
	other, _ := LoadOrCreateCA(filepath.Join(t.TempDir(), "other"))
	if _, err := VerifyPinnedChain(srv.Certificate, other.Pin(), "songbird-coordinator"); err == nil {
		t.Error("wrong pin accepted")
	}
	// A chain whose CA matches the pin but whose leaf was signed elsewhere.
	forged, _ := other.IssueServer("songbird-coordinator", nil, time.Hour)
	chain := [][]byte{forged.Certificate[0], ca.Cert.Raw}
	if _, err := VerifyPinnedChain(chain, ca.Pin(), "songbird-coordinator"); err == nil {
		t.Error("leaf from another authority accepted")
	}
	if _, err := VerifyPinnedChain(nil, ca.Pin(), "x"); err == nil {
		t.Error("empty chain accepted")
	}
	k2, err := ParseKey(EncodeKey(key))
	if err != nil || !k2.Equal(key) {
		t.Error("key round trip")
	}
}
