package audit

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const childEnv = "SONGBIRD_AUDIT_CHILD"

func TestMain(m *testing.M) {
	// A child appends N entries to the log named in the environment.
	if path := os.Getenv(childEnv); path != "" {
		n, _ := strconv.Atoi(os.Getenv("SONGBIRD_AUDIT_N"))
		l, err := Open(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for i := range n {
			if _, err := l.Append(System(), ModelAdded, Target{Kind: "model", Name: fmt.Sprintf("p%d-%d", os.Getpid(), i)}); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func verifyFile(t *testing.T, path string) Result {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	res, err := Verify(f)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestChainAcrossProcesses(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	const procs, each = 3, 100
	var wg sync.WaitGroup
	errs := make(chan error, procs)
	for range procs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.Env = append(os.Environ(), childEnv+"="+path, "SONGBIRD_AUDIT_N="+strconv.Itoa(each))
			if out, err := cmd.CombinedOutput(); err != nil {
				errs <- fmt.Errorf("%v: %s", err, out)
			}
		}()
	}
	// This process writes too.
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range each {
		if _, err := l.Append(OSUser(), KeyCreated, Target{Kind: "key", ID: strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	res := verifyFile(t, path)
	if res.Break != nil || res.Entries != (procs+1)*each || res.Head.Seq != int64((procs+1)*each) {
		t.Errorf("entries %d, head seq %d, break %v", res.Entries, res.Head.Seq, res.Break)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
}

func TestVerifyFindsTampering(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		l.Append(OSUser(), KeyRevoked, Target{Kind: "key", ID: fmt.Sprintf("k%d", i)})
	}
	data, _ := os.ReadFile(path)
	lines := strings.SplitAfter(strings.TrimSuffix(string(data), "\n"), "\n")
	if res := verifyFile(t, path); res.Break != nil || res.Entries != 5 {
		t.Fatalf("clean: %+v", res)
	}
	write := func(ls []string) string {
		p := filepath.Join(dir, fmt.Sprintf("t%d.jsonl", len(ls)))
		s := strings.Join(ls, "")
		if !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		os.WriteFile(p, []byte(s), 0o600)
		return p
	}
	edited := append([]string{}, lines...)
	edited[2] = strings.Replace(edited[2], `"k2"`, `"k9"`, 1)
	if res := verifyFile(t, write(edited)); res.Break == nil || res.Break.Line != 3 || !strings.Contains(res.Break.Reason, "changed") {
		t.Errorf("edited: %+v", res.Break)
	}
	removed := append(append([]string{}, lines[:2]...), lines[3:]...)
	if res := verifyFile(t, write(removed)); res.Break == nil || res.Break.Line != 3 || !strings.Contains(res.Break.Reason, "chain broken") {
		t.Errorf("removed: %+v", res.Break)
	}
	reordered := []string{lines[0], lines[2], lines[1], lines[3], lines[4]}
	p := filepath.Join(dir, "reordered.jsonl")
	os.WriteFile(p, []byte(strings.Join(reordered, "")+"\n"), 0o600)
	if res := verifyFile(t, p); res.Break == nil || res.Break.Line != 2 {
		t.Errorf("reordered: %+v", res.Break)
	}
	garbage := append([]string{}, lines...)
	garbage[4] = "not json\n"
	if res := verifyFile(t, write(garbage)); res.Break == nil || res.Break.Line != 5 {
		t.Errorf("garbage: %+v", res.Break)
	}
	// Removing the last line leaves a consistent but shorter chain: only an
	// anchor (the logged head hash) shows it.
	if res := verifyFile(t, write(lines[:4])); res.Break != nil || res.Head.Hash == lines[4] {
		t.Errorf("truncated: %+v", res)
	}
}

func TestUnwritableLogRefusesTheAction(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(path, 0o400)
	ran := false
	_, err = l.Do(OSUser(), KeyCreated, Target{}, func() (Target, error) { ran = true; return Target{}, nil })
	if !errors.Is(err, ErrNoAudit) || ran {
		t.Errorf("read-only log: err %v, action ran %v", err, ran)
	}
	// A torn last line also refuses, until someone looks.
	os.Chmod(path, 0o600)
	os.WriteFile(path, []byte(`{"seq":1`), 0o600)
	if _, err := l.Append(OSUser(), KeyCreated, Target{}); !errors.Is(err, ErrNoAudit) || !strings.Contains(err.Error(), "not complete") {
		t.Errorf("torn line: %v", err)
	}
	if _, err := Open(filepath.Join(path, "sub", "audit.jsonl")); !errors.Is(err, ErrNoAudit) {
		t.Errorf("unopenable path: %v", err)
	}
	// An action that fails writes nothing.
	os.WriteFile(path, nil, 0o600)
	if _, err := l.Do(OSUser(), KeyCreated, Target{}, func() (Target, error) { return Target{}, errors.New("no") }); err == nil {
		t.Error("failed action reported success")
	}
	if b, _ := os.ReadFile(path); len(b) != 0 {
		t.Errorf("failed action was audited: %s", b)
	}
}

func TestEachAndHead(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	if h, err := HeadOf(path); err != nil || h.Seq != 0 {
		t.Errorf("missing file: %+v %v", h, err)
	}
	l, _ := Open(path)
	l.Append(System(), ServerStarted, Target{Kind: "config", SHA256: "ab"})
	last, _ := l.Append(System(), ServerStopped, Target{})
	if h, _ := HeadOf(path); h.Hash != last.Hash {
		t.Errorf("head %+v", h)
	}
	var got []string
	f, _ := os.Open(path)
	defer f.Close()
	Each(f, func(e Entry) bool { got = append(got, e.Action); return true })
	if strings.Join(got, ",") != "server.started,server.stopped" {
		t.Errorf("each: %v", got)
	}
	var long bytes.Buffer
	long.WriteString(strings.Repeat("x", MaxLine+10) + "\n")
	if res, _ := Verify(&long); res.Break == nil || res.Break.Reason != "line too long" {
		t.Errorf("long line: %+v", res.Break)
	}
}
