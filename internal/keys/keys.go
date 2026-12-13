// Package keys creates, parses and verifies Songbird API keys.
//
// A key reads sb_<id>_<secret>. The id (12 characters) is public and appears
// in logs and records. The secret is 32 random bytes; only its SHA-256 is
// stored, and it is never logged. Both parts use the lowercase base32
// alphabet, which has no underscore, so the key splits unambiguously.
package keys

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/flightway01/songbird/internal/store"
)

const (
	// Prefix starts every key.
	Prefix = "sb_"
	// IDLen is the length of the public id.
	IDLen = 12
	// SecretBytes is the amount of randomness in the secret.
	SecretBytes = 32
	// alphabet is lowercase RFC 4648 base32.
	alphabet = "abcdefghijklmnopqrstuvwxyz234567"
)

var secretEncoding = base32.NewEncoding(alphabet).WithPadding(base32.NoPadding)

// SecretLen is the encoded length of the secret.
var SecretLen = secretEncoding.EncodedLen(SecretBytes)

// Errors returned by Parse and Verify. The gateway answers all of them with
// the same 401; they differ only in the route record's error class.
var (
	ErrMalformed   = errors.New("malformed key")
	ErrUnknown     = errors.New("unknown key id")
	ErrWrongSecret = errors.New("wrong secret")
	ErrRevoked     = errors.New("key revoked")
	ErrExpired     = errors.New("key expired")
)

// Key is the public view of a stored key: everything but the hash.
type Key struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Team        string    `json:"team"`
	DefaultRepo string    `json:"default_repo"`
	RepoLocked  bool      `json:"repo_locked"`
	Created     time.Time `json:"created"`
	Expires     time.Time `json:"expires,omitzero"`
	Revoked     time.Time `json:"revoked,omitzero"`
	LastUsed    time.Time `json:"last_used,omitzero"`
}

// Status is "active", "revoked" or "expired" at time now.
func (k Key) Status(now time.Time) string {
	switch {
	case !k.Revoked.IsZero():
		return "revoked"
	case !k.Expires.IsZero() && !now.Before(k.Expires):
		return "expired"
	}
	return "active"
}

// FromStored drops the hash.
func FromStored(s store.Key) Key {
	return Key{ID: s.ID, Name: s.Name, Team: s.Team, DefaultRepo: s.DefaultRepo, RepoLocked: s.RepoLocked,
		Created: s.Created, Expires: s.Expires, Revoked: s.Revoked, LastUsed: s.LastUsed}
}

// Parse splits a presented key into id and secret, checking the format only.
func Parse(key string) (id, secret string, err error) {
	rest, ok := strings.CutPrefix(key, Prefix)
	if !ok || len(rest) != IDLen+1+SecretLen || rest[IDLen] != '_' {
		return "", "", ErrMalformed
	}
	id, secret = rest[:IDLen], rest[IDLen+1:]
	if !inAlphabet(id) || !inAlphabet(secret) {
		return "", "", ErrMalformed
	}
	return id, secret, nil
}

// ValidID reports whether s has the form of a key id.
func ValidID(s string) bool { return len(s) == IDLen && inAlphabet(s) }

func inAlphabet(s string) bool {
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(alphabet, s[i]) < 0 {
			return false
		}
	}
	return true
}

// HashSecret is the stored form of a secret.
func HashSecret(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}

// newID returns IDLen characters from crypto/rand. 256 is a multiple of 32,
// so taking each byte modulo 32 is unbiased.
func newID() string {
	b := make([]byte, IDLen)
	rand.Read(b) // never returns an error; it aborts the program instead
	for i := range b {
		b[i] = alphabet[b[i]&31]
	}
	return string(b)
}

func newSecret() string {
	b := make([]byte, SecretBytes)
	rand.Read(b)
	return secretEncoding.EncodeToString(b)
}

// CreateParams describes a new key.
type CreateParams struct {
	Name        string
	Team        string
	DefaultRepo string
	// RepoLocked refuses requests that name a repo other than DefaultRepo.
	RepoLocked bool
	// TTL is how long the key lives; 0 means it never expires.
	TTL time.Duration
}

// Create makes a key, stores its hash and returns the full key, which is
// shown once and never stored.
func Create(ctx context.Context, s store.Store, p CreateParams, now time.Time) (string, Key, error) {
	if strings.TrimSpace(p.Name) == "" {
		return "", Key{}, errors.New("a key needs a name")
	}
	for _, f := range []struct{ what, v string }{{"name", p.Name}, {"team", p.Team}, {"repo", p.DefaultRepo}} {
		if err := checkLabel(f.what, f.v); err != nil {
			return "", Key{}, err
		}
	}
	if p.RepoLocked && p.DefaultRepo == "" {
		return "", Key{}, errors.New("a repo-locked key needs a repo")
	}
	if p.TTL < 0 {
		return "", Key{}, errors.New("expiry must not be negative")
	}
	now = now.UTC()
	for range 5 {
		id, secret := newID(), newSecret()
		rec := store.Key{ID: id, SecretHash: HashSecret(secret), Name: p.Name, Team: p.Team,
			DefaultRepo: p.DefaultRepo, RepoLocked: p.RepoLocked, Created: now}
		if p.TTL > 0 {
			rec.Expires = now.Add(p.TTL)
		}
		err := s.CreateKey(ctx, rec)
		if errors.Is(err, store.ErrExists) {
			continue
		}
		if err != nil {
			return "", Key{}, err
		}
		return Prefix + id + "_" + secret, FromStored(rec), nil
	}
	return "", Key{}, errors.New("could not find a free key id")
}

// ParseTTL reads an expiry such as "90d", "12h" or "30m". "" and "never"
// mean no expiry.
func ParseTTL(s string) (time.Duration, error) {
	if s == "" || s == "never" {
		return 0, nil
	}
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n <= 0 || n > 36500 {
			return 0, fmt.Errorf("invalid expiry %q: days must be a whole number from 1 to 36500", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid expiry %q: use a form such as 90d, 12h or 30m, or never", s)
	}
	return d, nil
}

// MaxLabel is the longest name, team or repo a key may carry.
const MaxLabel = 64

// checkLabel keeps key labels to printable text, so they are safe to show
// in a terminal and in logs.
func checkLabel(what, v string) error {
	if len(v) > MaxLabel {
		return fmt.Errorf("the key's %s must be at most %d characters", what, MaxLabel)
	}
	for _, r := range v {
		if !unicode.IsPrint(r) {
			return fmt.Errorf("the key's %s must be printable text (no control or formatting characters)", what)
		}
	}
	return nil
}
