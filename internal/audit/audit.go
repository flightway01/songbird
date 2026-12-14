// Package audit keeps the audit log of admin actions: one JSON line per
// action, each holding the hash of the line before it, so that changing,
// removing or reordering a line breaks the chain where it happened.
//
// This is tamper-evident, not tamper-proof: anyone who can rewrite the whole
// file can write a new, consistent chain. The defence is the anchors: the
// server logs the head hash at start and once an hour, and a log shipped
// elsewhere keeps them, so a rewritten chain no longer matches them.
//
// Entries hold ids, names and hashes only, never a key, a token or any
// other secret. The command line and the server write the same file from
// different processes, so every append happens under an exclusive file
// lock, after reading the current head under that lock.
package audit

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"syscall"
	"time"
)

// Actions, a fixed vocabulary.
const (
	KeyCreated       = "key.created"
	KeyRevoked       = "key.revoked"
	ServerStarted    = "server.started"
	ServerStopped    = "server.stopped"
	RoutingTableLoad = "routing_table.loaded"
)

// Actions lists the vocabulary, for validation and help.
var Actions = []string{KeyCreated, KeyRevoked, ServerStarted, ServerStopped, RoutingTableLoad}

// PastActions were written by versions before 14 December 2026, which
// managed machines and model files. Nothing writes them now; a log that
// holds them still verifies, and `songbird audit list --action` still
// finds them.
var PastActions = []string{"machine.invited", "machine.approved", "machine.joined", "machine.revoked",
	"model.added", "model.removed"}

// Actor kinds.
const (
	ActorOSUser = "os_user" // a command-line action: the operating-system user
	ActorSystem = "system"  // the server itself
	// A signed-in identity ("identity") is reserved for later.
)

// Actor is who did it.
type Actor struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// Target is what it was done to: ids, names and hashes only.
type Target struct {
	Kind string `json:"kind,omitempty"` // key, config, routing_table (machine, invite, model in older logs)
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	// SHA256 is the hash of a file (the config, the routing table, a model
	// file), never its contents.
	SHA256 string `json:"sha256,omitempty"`
	// Detail is a short fixed-vocabulary note.
	Detail string `json:"detail,omitempty"`
}

// Entry is one line of the log. Hash is the SHA-256 of the entry's
// canonical form (this struct, encoded as JSON with Hash empty).
type Entry struct {
	Seq    int64     `json:"seq"`
	Time   time.Time `json:"time"`
	Actor  Actor     `json:"actor"`
	Action string    `json:"action"`
	Target Target    `json:"target"`
	Prev   string    `json:"prev"`
	Hash   string    `json:"hash"`
}

// Genesis is the prev of the first entry.
var Genesis = hex.EncodeToString(make([]byte, sha256.Size))

// canonical is the entry encoded with Hash empty. Field order is the
// struct's; time is UTC with nanoseconds.
func (e Entry) canonical() []byte {
	e.Hash = ""
	e.Time = e.Time.UTC()
	b, _ := json.Marshal(e)
	return b
}

// Sum computes the entry's hash.
func (e Entry) Sum() string {
	s := sha256.Sum256(e.canonical())
	return hex.EncodeToString(s[:])
}

// MaxLine bounds one entry; longer lines are a break in the chain.
const MaxLine = 16 << 10

// ErrNoAudit wraps every failure to write the audit log, so callers can say
// the action was refused for that reason.
var ErrNoAudit = errors.New("audit log cannot be written")

// Log appends to one audit file.
type Log struct {
	path string
	now  func() time.Time
}

// Open returns the log at path, creating the file (0600) and its directory
// (0700) if needed, and checks that it can be locked and written.
func Open(path string) (*Log, error) {
	l := &Log{path: path, now: time.Now}
	f, err := l.open()
	if err != nil {
		return nil, err
	}
	f.Close()
	return l, nil
}

// Path is the file the log writes.
func (l *Log) Path() string { return l.path }

func (l *Log) open() (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoAudit, err)
	}
	f, err := os.OpenFile(l.path, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoAudit, err)
	}
	return f, nil
}

// Do runs action and, if it succeeds, appends an entry for it, holding the
// file lock throughout so no other process writes in between. It first
// checks the log can be written (open, locked, its last line whole), so a
// log that cannot be written refuses the action before anything is done.
// If the append itself then fails, Do returns an error wrapping ErrNoAudit
// and the action's effect stands; callers undo what they can.
func (l *Log) Do(actor Actor, act string, target Target, action func() (Target, error)) (Entry, error) {
	f, err := l.open()
	if err != nil {
		return Entry{}, err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return Entry{}, fmt.Errorf("%w: lock: %v", ErrNoAudit, err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	last, err := lastEntry(f)
	if err != nil {
		return Entry{}, err
	}
	if action != nil {
		t, err := action()
		if err != nil {
			return Entry{}, err
		}
		if t != (Target{}) {
			target = t
		}
	}
	e := Entry{Seq: last.Seq + 1, Time: l.now().UTC(), Actor: actor, Action: act, Target: target, Prev: last.Hash}
	if last.Hash == "" {
		e.Prev = Genesis
	}
	e.Hash = e.Sum()
	line, _ := json.Marshal(e)
	line = append(line, '\n')
	if _, err := f.Write(line); err != nil {
		return Entry{}, fmt.Errorf("%w: %v", ErrNoAudit, err)
	}
	if err := f.Sync(); err != nil {
		return Entry{}, fmt.Errorf("%w: %v", ErrNoAudit, err)
	}
	return e, nil
}

// Append records an action that has already happened.
func (l *Log) Append(actor Actor, act string, target Target) (Entry, error) {
	return l.Do(actor, act, target, nil)
}

// lastEntry reads the file's last line. An empty file gives a zero entry.
// A last line that is not whole, or does not decode, is an error: the log
// must be checked with `songbird audit verify` before anything is added.
func lastEntry(f *os.File) (Entry, error) {
	st, err := f.Stat()
	if err != nil {
		return Entry{}, fmt.Errorf("%w: %v", ErrNoAudit, err)
	}
	size := st.Size()
	if size == 0 {
		return Entry{}, nil
	}
	n := min(size, MaxLine+1)
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, size-n); err != nil && err != io.EOF {
		return Entry{}, fmt.Errorf("%w: %v", ErrNoAudit, err)
	}
	if buf[len(buf)-1] != '\n' {
		return Entry{}, fmt.Errorf("%w: its last line is not complete; run `songbird audit verify`", ErrNoAudit)
	}
	buf = buf[:len(buf)-1]
	if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
		buf = buf[i+1:]
	} else if n < size {
		return Entry{}, fmt.Errorf("%w: its last line is longer than %d bytes; run `songbird audit verify`", ErrNoAudit, MaxLine)
	}
	var e Entry
	if err := json.Unmarshal(buf, &e); err != nil || e.Hash == "" {
		return Entry{}, fmt.Errorf("%w: its last line does not decode; run `songbird audit verify`", ErrNoAudit)
	}
	return e, nil
}

// OSUser is the actor for command-line actions: the operating-system user
// running the command.
func OSUser() Actor {
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	if name == "" {
		name = os.Getenv("USER")
	}
	if name == "" {
		name = "unknown"
	}
	return Actor{Kind: ActorOSUser, Name: name}
}

// System is the actor for the server's own actions.
func System() Actor { return Actor{Kind: ActorSystem, Name: "songbird serve"} }

// Break describes where a chain stops holding.
type Break struct {
	Line   int    // 1-based line number
	Seq    int64  // the entry's seq, when it decoded
	Reason string // fixed words
}

func (b *Break) Error() string {
	return fmt.Sprintf("line %d (seq %d): %s", b.Line, b.Seq, b.Reason)
}

// Result is what Verify found.
type Result struct {
	Entries int
	Head    Entry  // the last entry, when the chain holds
	Break   *Break // the first break, or nil
}

// Verify walks the chain from r, in bounded memory, and stops at the first
// break: a line that does not decode, a hash that does not match the
// entry, a prev that is not the previous entry's hash, or a seq that does
// not follow on.
func Verify(r io.Reader) (Result, error) {
	var res Result
	br := bufio.NewReaderSize(r, 64<<10)
	prev := Entry{Hash: Genesis}
	for line := 1; ; line++ {
		b, err := readLine(br)
		if err == io.EOF {
			return res, nil
		}
		if err != nil {
			if errors.Is(err, errLongLine) {
				res.Break = &Break{Line: line, Reason: "line too long"}
				return res, nil
			}
			return res, err
		}
		var e Entry
		if err := json.Unmarshal(b, &e); err != nil {
			res.Break = &Break{Line: line, Seq: prev.Seq + 1, Reason: "line does not decode"}
			return res, nil
		}
		switch {
		case e.Sum() != e.Hash:
			res.Break = &Break{Line: line, Seq: e.Seq, Reason: "entry changed: its hash does not match its contents"}
		case e.Prev != prev.Hash:
			res.Break = &Break{Line: line, Seq: e.Seq, Reason: "chain broken: prev is not the previous entry's hash (a line removed, added or moved)"}
		case e.Seq != prev.Seq+1:
			res.Break = &Break{Line: line, Seq: e.Seq, Reason: fmt.Sprintf("sequence broken: expected %d", prev.Seq+1)}
		}
		if res.Break != nil {
			return res, nil
		}
		res.Entries++
		res.Head = e
		prev = e
	}
}

var errLongLine = errors.New("line too long")

// readLine reads one line without its newline; a line over MaxLine is
// errLongLine. A final line without a newline is returned as is.
func readLine(br *bufio.Reader) ([]byte, error) {
	var out []byte
	for {
		b, err := br.ReadSlice('\n')
		out = append(out, b...)
		if len(out) > MaxLine+1 {
			for errors.Is(err, bufio.ErrBufferFull) { // skip the rest of the line
				_, err = br.ReadSlice('\n')
			}
			return nil, errLongLine
		}
		switch {
		case err == nil:
			return bytes.TrimSuffix(out, []byte("\n")), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err == io.EOF && len(out) > 0:
			return out, nil
		default:
			return nil, err
		}
	}
}

// Each calls f for every entry that decodes, in order, in bounded memory.
func Each(r io.Reader, f func(Entry) bool) error {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		b, err := readLine(br)
		if err == io.EOF {
			return nil
		}
		if err != nil && !errors.Is(err, errLongLine) {
			return err
		}
		var e Entry
		if err != nil || json.Unmarshal(b, &e) != nil {
			continue
		}
		if !f(e) {
			return nil
		}
	}
}

// FileSHA256 is the hex SHA-256 of a file's contents.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// HeadOf returns the last entry of the log at path (zero for none).
func HeadOf(path string) (Entry, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return Entry{}, nil
	}
	if err != nil {
		return Entry{}, err
	}
	defer f.Close()
	return lastEntry(f)
}
