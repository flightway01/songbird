package keys

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/store"
)

func newStore(t *testing.T) *store.SQLite {
	t.Helper()
	s, err := store.OpenSQLite(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// clock is a settable test clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

var keyRe = regexp.MustCompile(`^sb_[a-z2-7]{12}_[a-z2-7]{52}$`)

func TestCreateFormatAndStorage(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ctx := context.Background()
	now := time.Now()
	full, k, err := Create(ctx, s, CreateParams{Name: "ci", Team: "pay", DefaultRepo: "api", TTL: time.Hour}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !keyRe.MatchString(full) {
		t.Fatalf("key %q does not match the format", full)
	}
	id, secret, err := Parse(full)
	if err != nil || id != k.ID || !ValidID(id) {
		t.Fatalf("Parse = %q, %v", id, err)
	}
	rec, err := s.GetKey(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if string(rec.SecretHash) != string(HashSecret(secret)) {
		t.Error("stored hash is not SHA-256 of the secret")
	}
	if strings.Contains(string(rec.SecretHash), secret) {
		t.Error("secret stored in clear")
	}
	if rec.Name != "ci" || rec.Team != "pay" || rec.DefaultRepo != "api" || !rec.Expires.Equal(now.Add(time.Hour).UTC()) {
		t.Errorf("stored record: %+v", rec)
	}
	// Two keys never collide.
	full2, _, err := Create(ctx, s, CreateParams{Name: "ci"}, now)
	if err != nil || full2 == full {
		t.Fatalf("second key: %v", err)
	}
	if _, _, err := Create(ctx, s, CreateParams{Name: " "}, now); err == nil {
		t.Error("created a key without a name")
	}
	if _, _, err := Create(ctx, s, CreateParams{Name: "x", TTL: -1}, now); err == nil {
		t.Error("created a key with a negative ttl")
	}
}

func TestParseRejects(t *testing.T) {
	t.Parallel()
	good := "sb_" + strings.Repeat("a", 12) + "_" + strings.Repeat("b", 52)
	if _, _, err := Parse(good); err != nil {
		t.Fatalf("good key rejected: %v", err)
	}
	for _, bad := range []string{
		"", "sb_", "xx" + good[2:], good + "a", good[:len(good)-1],
		strings.Replace(good, "_", "-", 2),
		"sb_" + strings.Repeat("A", 12) + "_" + strings.Repeat("b", 52),
		"sb_" + strings.Repeat("a", 12) + "_" + strings.Repeat("1", 52),
		"sb_" + strings.Repeat("a", 13) + strings.Repeat("b", 52),
	} {
		if _, _, err := Parse(bad); !errors.Is(err, ErrMalformed) {
			t.Errorf("Parse(%q) = %v, want ErrMalformed", bad, err)
		}
	}
}

func TestParseTTL(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]time.Duration{"": 0, "never": 0, "90d": 90 * 24 * time.Hour, "12h": 12 * time.Hour, "30m": 30 * time.Minute} {
		if got, err := ParseTTL(in); err != nil || got != want {
			t.Errorf("ParseTTL(%q) = %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"0d", "-1d", "xd", "-5m", "0s", "soon"} {
		if _, err := ParseTTL(in); err == nil {
			t.Errorf("ParseTTL(%q) accepted", in)
		}
	}
}

func TestVerifyOutcomes(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ctx := context.Background()
	clk := &clock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	v := NewVerifier(s, VerifierOptions{CacheTTL: 0, Now: clk.Now})
	defer v.Close()

	good, k, _ := Create(ctx, s, CreateParams{Name: "a", Team: "t"}, clk.Now())
	got, err := v.Verify(ctx, good)
	if err != nil || got.ID != k.ID || got.Team != "t" {
		t.Fatalf("Verify good = %+v, %v", got, err)
	}

	id, secret, _ := Parse(good)
	wrong := Prefix + id + "_" + strings.Repeat("a", len(secret))
	if got, err := v.Verify(ctx, wrong); !errors.Is(err, ErrWrongSecret) || got.ID != id {
		t.Errorf("wrong secret: %+v, %v", got, err)
	}
	unknown := Prefix + strings.Repeat("z", IDLen) + "_" + secret
	if got, err := v.Verify(ctx, unknown); !errors.Is(err, ErrUnknown) || got.ID != strings.Repeat("z", IDLen) {
		t.Errorf("unknown: %+v, %v", got, err)
	}
	if _, err := v.Verify(ctx, "nonsense"); !errors.Is(err, ErrMalformed) {
		t.Errorf("malformed: %v", err)
	}

	exp, _, _ := Create(ctx, s, CreateParams{Name: "b", TTL: time.Hour}, clk.Now())
	if _, err := v.Verify(ctx, exp); err != nil {
		t.Fatal(err)
	}
	clk.Add(time.Hour)
	if _, err := v.Verify(ctx, exp); !errors.Is(err, ErrExpired) {
		t.Errorf("expired: %v", err)
	}

	if err := s.RevokeKey(ctx, k.ID, clk.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(ctx, good); !errors.Is(err, ErrRevoked) {
		t.Errorf("revoked: %v", err)
	}
}

func TestRevocationWindow(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ctx := context.Background()
	clk := &clock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	ttl := 5 * time.Second
	v := NewVerifier(s, VerifierOptions{CacheTTL: ttl, Now: clk.Now})
	defer v.Close()

	full, k, _ := Create(ctx, s, CreateParams{Name: "a"}, clk.Now())
	if _, err := v.Verify(ctx, full); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeKey(ctx, k.ID, clk.Now()); err != nil {
		t.Fatal(err)
	}
	// Inside the window the cached verdict still holds.
	clk.Add(ttl - time.Millisecond)
	if _, err := v.Verify(ctx, full); err != nil {
		t.Errorf("within the cache window: %v", err)
	}
	// A wrong secret is still refused from the cache.
	id, secret, _ := Parse(full)
	if _, err := v.Verify(ctx, Prefix+id+"_"+strings.Repeat("a", len(secret))); !errors.Is(err, ErrWrongSecret) {
		t.Errorf("wrong secret against cache: %v", err)
	}
	// Once the window has passed the revocation is seen.
	clk.Add(time.Millisecond)
	if _, err := v.Verify(ctx, full); !errors.Is(err, ErrRevoked) {
		t.Errorf("after the cache window: %v, want ErrRevoked", err)
	}
}

// countingStore counts TouchKey calls and can block them.
type countingStore struct {
	store.Store
	touches atomic.Int64
	block   chan struct{}
}

func (c *countingStore) TouchKey(ctx context.Context, id string, at time.Time) error {
	c.touches.Add(1)
	if c.block != nil {
		<-c.block
	}
	return c.Store.TouchKey(ctx, id, at)
}

func TestLastUsedThrottledAndNonBlocking(t *testing.T) {
	t.Parallel()
	base := newStore(t)
	cs := &countingStore{Store: base, block: make(chan struct{})}
	ctx := context.Background()
	clk := &clock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	v := NewVerifier(cs, VerifierOptions{CacheTTL: time.Hour, Now: clk.Now})

	full, k, _ := Create(ctx, cs, CreateParams{Name: "a"}, clk.Now())
	// The store blocks every write; Verify must still return at once.
	done := make(chan struct{})
	go func() {
		for range 100 {
			if _, err := v.Verify(ctx, full); err != nil {
				t.Error(err)
			}
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Verify blocked on the last-used write")
	}
	clk.Add(TouchInterval - time.Second)
	v.Verify(ctx, full)
	clk.Add(time.Second)
	v.Verify(ctx, full)
	close(cs.block)
	v.Close()
	if n := cs.touches.Load(); n != 2 {
		t.Errorf("last-used writes = %d, want 2 (one per minute)", n)
	}
	rec, _ := base.GetKey(ctx, k.ID)
	if !rec.LastUsed.Equal(clk.Now()) {
		t.Errorf("last used = %v, want %v", rec.LastUsed, clk.Now())
	}
	v.Close() // idempotent
}

func TestStatus(t *testing.T) {
	t.Parallel()
	now := time.Now()
	if (Key{}).Status(now) != "active" || (Key{Revoked: now}).Status(now) != "revoked" ||
		(Key{Expires: now}).Status(now) != "expired" || (Key{Expires: now.Add(time.Second)}).Status(now) != "active" {
		t.Error("Status")
	}
}

// lookupStore counts GetKey calls.
type lookupStore struct {
	store.Store
	gets atomic.Int64
}

func (l *lookupStore) GetKey(ctx context.Context, id string) (store.Key, error) {
	l.gets.Add(1)
	return l.Store.GetKey(ctx, id)
}

func TestUnknownIDsCachedNegatively(t *testing.T) {
	t.Parallel()
	ls := &lookupStore{Store: newStore(t)}
	ctx := context.Background()
	clk := &clock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	ttl := 5 * time.Second
	v := NewVerifier(ls, VerifierOptions{CacheTTL: ttl, Now: clk.Now})
	defer v.Close()
	// A well-formed key for an id that does not exist, built at run time.
	full, _, _ := Create(ctx, newStore(t), CreateParams{Name: "elsewhere"}, clk.Now())
	for range 5 {
		if _, err := v.Verify(ctx, full); !errors.Is(err, ErrUnknown) {
			t.Fatalf("unknown id: %v", err)
		}
	}
	if n := ls.gets.Load(); n != 1 {
		t.Errorf("store lookups for one unknown id within the window = %d, want 1", n)
	}
	clk.Add(ttl)
	v.Verify(ctx, full)
	if n := ls.gets.Load(); n != 2 {
		t.Errorf("after the window lookups = %d, want 2", n)
	}
}

// stallStore blocks GetKey until released.
type stallStore struct {
	store.Store
	release chan struct{}
}

func (s *stallStore) GetKey(ctx context.Context, id string) (store.Key, error) {
	<-s.release
	return s.Store.GetKey(ctx, id)
}

func TestLookupBoundedWhenStoreStalls(t *testing.T) {
	t.Parallel()
	base := newStore(t)
	ss := &stallStore{Store: base, release: make(chan struct{})}
	full, _, _ := Create(context.Background(), base, CreateParams{Name: "a"}, time.Now())
	v := NewVerifier(ss, VerifierOptions{})
	v.lookupTimeout = 50 * time.Millisecond
	defer v.Close()
	start := time.Now()
	if _, err := v.Verify(context.Background(), full); !errors.Is(err, ErrStoreSlow) {
		t.Errorf("stalled store: %v", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Errorf("lookup waited %v", el)
	}
	close(ss.release)
	if _, err := v.Verify(context.Background(), full); err != nil {
		t.Errorf("after the store recovers: %v", err)
	}
}
