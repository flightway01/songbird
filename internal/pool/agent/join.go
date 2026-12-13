package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/flightway01/songbird/internal/pool/pki"
	"github.com/flightway01/songbird/internal/pool/wire"
)

// Files in the agent's data directory. Every file is 0600, the directory
// 0700. The private key is made here and never leaves the machine.
const (
	StateFile = "agent.json"
	KeyFile   = "machine.key"
	CertFile  = "machine.pem"
	CAFile    = "ca.pem"
)

// State is what the agent remembers between runs.
type State struct {
	MachineID   string `json:"machine_id"`
	Coordinator string `json:"coordinator"`
	Name        string `json:"name"`
	Class       string `json:"class"`
}

// JoinOptions are the arguments of `songbird agent join`.
type JoinOptions struct {
	Coordinator string // host:port
	Token       string
	Pin         string // sha256:<hex>
	DataDir     string
	Name        string
	Class       string
}

// Join enrols this machine: it checks the coordinator's authority against
// the pin, makes a key, sends the invite token with a signing request and
// stores the certificate it gets back.
func Join(ctx context.Context, o JoinOptions) (State, error) {
	if o.Class != wire.ClassLaptop && o.Class != wire.ClassServer {
		return State{}, fmt.Errorf("class must be %s or %s", wire.ClassServer, wire.ClassLaptop)
	}
	if err := os.MkdirAll(o.DataDir, 0o700); err != nil {
		return State{}, err
	}
	if _, err := os.Stat(filepath.Join(o.DataDir, StateFile)); err == nil {
		return State{}, errors.New("this data directory already holds a joined machine")
	}
	key, err := pki.NewKey()
	if err != nil {
		return State{}, err
	}
	csr, err := pki.CSR(key)
	if err != nil {
		return State{}, err
	}
	hostname, _ := os.Hostname()
	body, _ := json.Marshal(wire.JoinRequest{Token: o.Token, CSR: string(csr), Name: o.Name, Hostname: hostname, Class: o.Class})

	var pinned *x509.Certificate
	tr := &http.Transport{
		DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS13,
			ServerName: wire.ServerName,
			// The public trust store is not used: the chain is checked
			// against the pin from the join command instead.
			InsecureSkipVerify: true,
			VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
				ca, err := pki.VerifyPinnedChain(raw, o.Pin, wire.ServerName)
				pinned = ca
				return err
			},
		},
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 30 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+o.Coordinator+wire.PathJoin, bytes.NewReader(body))
	if err != nil {
		return State{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return State{}, fmt.Errorf("join: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		json.Unmarshal(data, &e)
		return State{}, fmt.Errorf("join refused: %s", wire.Clean(e.Error, wire.MaxError))
	}
	var jr wire.JoinResponse
	if err := json.Unmarshal(data, &jr); err != nil {
		return State{}, fmt.Errorf("join: bad answer: %w", err)
	}
	if !wire.ValidMachineID(jr.MachineID) {
		return State{}, errors.New("join: coordinator sent a malformed machine id")
	}
	ca, err := pki.ParseCert([]byte(jr.CA))
	if err != nil || pinned == nil || !ca.Equal(pinned) {
		return State{}, errors.New("join: authority in the answer is not the pinned one")
	}
	if _, err := tls.X509KeyPair([]byte(jr.Cert), pki.EncodeKey(key)); err != nil {
		return State{}, fmt.Errorf("join: certificate does not match the key: %w", err)
	}
	st := State{MachineID: jr.MachineID, Coordinator: o.Coordinator, Name: o.Name, Class: o.Class}
	stJSON, _ := json.MarshalIndent(st, "", "  ")
	for _, f := range []struct {
		name string
		data []byte
	}{{KeyFile, pki.EncodeKey(key)}, {CertFile, []byte(jr.Cert)}, {CAFile, []byte(jr.CA)}, {StateFile, stJSON}} {
		if err := writePrivate(filepath.Join(o.DataDir, f.name), f.data); err != nil {
			return State{}, err
		}
	}
	return st, nil
}

// writePrivate writes a 0600 file atomically.
func writePrivate(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// LoadState reads a joined machine's state.
func LoadState(dir string) (State, error) {
	data, err := os.ReadFile(filepath.Join(dir, StateFile))
	if err != nil {
		return State{}, fmt.Errorf("not joined (run `songbird agent join` first): %w", err)
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return State{}, err
	}
	return st, nil
}
