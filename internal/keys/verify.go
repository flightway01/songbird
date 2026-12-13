package keys

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/flightway01/songbird/internal/store"
)

// TouchInterval is the least time between two "last used" writes for a key.
const TouchInterval = time.Minute

// maxCached bounds the verified-key cache.
const maxCached = 10000

// Verifier checks presented keys against the store, caching what it reads
// for TTL so that a revocation takes effect within that window.
type Verifier struct {
	store  store.Store
	ttl    time.Duration
	now    func() time.Time
	logger *slog.Logger

	mu      sync.Mutex
	cache   map[string]cachedKey
	touched map[string]time.Time

	lookupTimeout time.Duration // StoreTimeout when 0; tests shorten it
	slots         chan struct{} // lookups in flight, at most maxLookups

	touches chan touch
	done    chan struct{}
	wg      sync.WaitGroup
	closer  sync.Once
}

type cachedKey struct {
	rec     store.Key
	fetched time.Time
	missing bool // the store has no key with this id
}

type touch struct {
	id string
	at time.Time
}

// VerifierOptions configures a Verifier.
type VerifierOptions struct {
	// CacheTTL is how long a key read from the store is trusted. 0 turns the
	// cache off.
	CacheTTL time.Duration
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// Logger receives failures to record "last used"; slog.Default when nil.
	Logger *slog.Logger
}

// NewVerifier starts a verifier. Close stops its background writer.
func NewVerifier(s store.Store, o VerifierOptions) *Verifier {
	v := &Verifier{
		store:   s,
		ttl:     o.CacheTTL,
		now:     o.Now,
		logger:  o.Logger,
		cache:   map[string]cachedKey{},
		touched: map[string]time.Time{},
		touches: make(chan touch, 256),
		slots:   make(chan struct{}, maxLookups),
		done:    make(chan struct{}),
	}
	if v.now == nil {
		v.now = time.Now
	}
	if v.logger == nil {
		v.logger = slog.Default()
	}
	v.wg.Add(1)
	go v.writeTouches()
	return v
}

// Close stops the background writer after writing what is queued.
func (v *Verifier) Close() {
	v.closer.Do(func() {
		close(v.done)
		v.wg.Wait()
	})
}

// Verify checks a presented key. On success it returns the key's public
// view. On failure the returned Key carries the id when the key was well
// formed, so callers can record which key failed; the error is one of
// ErrMalformed, ErrUnknown, ErrWrongSecret, ErrRevoked, ErrExpired, or a
// storage error.
func (v *Verifier) Verify(ctx context.Context, presented string) (Key, error) {
	id, secret, err := Parse(presented)
	if err != nil {
		return Key{}, err
	}
	now := v.now()
	rec, err := v.lookup(ctx, id, now)
	if errors.Is(err, store.ErrNotFound) {
		return Key{ID: id}, ErrUnknown
	}
	if err != nil {
		return Key{ID: id}, err
	}
	if subtle.ConstantTimeCompare(HashSecret(secret), rec.SecretHash) != 1 {
		return Key{ID: id}, ErrWrongSecret
	}
	k := FromStored(rec)
	switch k.Status(now) {
	case "revoked":
		return k, ErrRevoked
	case "expired":
		return k, ErrExpired
	}
	v.touch(id, now, rec.LastUsed)
	return k, nil
}

func (v *Verifier) lookup(ctx context.Context, id string, now time.Time) (store.Key, error) {
	if v.ttl > 0 {
		v.mu.Lock()
		c, ok := v.cache[id]
		v.mu.Unlock()
		if ok && now.Sub(c.fetched) < v.ttl {
			if c.missing {
				return store.Key{}, store.ErrNotFound
			}
			return c.rec, nil
		}
	}
	rec, err := v.getKey(ctx, id)
	missing := errors.Is(err, store.ErrNotFound)
	if err != nil && !missing {
		return store.Key{}, err
	}
	// Unknown ids are cached too, for the same window, so a stream of made-up
	// ids does not reach the database each time.
	if v.ttl > 0 {
		v.mu.Lock()
		if len(v.cache) >= maxCached {
			for k, c := range v.cache {
				if now.Sub(c.fetched) >= v.ttl {
					delete(v.cache, k)
				}
			}
			if len(v.cache) >= maxCached {
				clear(v.cache)
			}
		}
		v.cache[id] = cachedKey{rec: rec, fetched: now, missing: missing}
		v.mu.Unlock()
	}
	return rec, err
}

// StoreTimeout bounds one key lookup in the store. A store that does not
// answer in time (a stalled disk) fails the request with a storage error
// instead of holding it.
const StoreTimeout = 5 * time.Second

// maxLookups bounds lookups in flight, so a stalled store cannot gather an
// unbounded number of waiting goroutines.
const maxLookups = 64

// ErrStoreSlow means the store did not answer a key lookup in time, or too
// many lookups were already waiting on it.
var ErrStoreSlow = errors.New("key store did not answer in time")

// getKey reads a key with a hard bound on the wait: the read runs in its own
// goroutine, which finishes on its own once the store answers. Waiting for
// a free lookup slot counts against the same bound.
func (v *Verifier) getKey(ctx context.Context, id string) (store.Key, error) {
	ctx, cancel := context.WithTimeout(ctx, v.storeTimeout())
	select {
	case v.slots <- struct{}{}:
	case <-ctx.Done():
		cancel()
		if ctx.Err() == context.DeadlineExceeded {
			return store.Key{}, ErrStoreSlow
		}
		return store.Key{}, ctx.Err()
	}
	type result struct {
		k   store.Key
		err error
	}
	ch := make(chan result, 1)
	go func() {
		defer func() { <-v.slots }()
		k, err := v.store.GetKey(ctx, id)
		ch <- result{k, err}
	}()
	select {
	case r := <-ch:
		cancel()
		return r.k, r.err
	case <-ctx.Done():
		cancel()
		if ctx.Err() == context.DeadlineExceeded {
			return store.Key{}, ErrStoreSlow
		}
		return store.Key{}, ctx.Err()
	}
}

func (v *Verifier) storeTimeout() time.Duration {
	if v.lookupTimeout > 0 {
		return v.lookupTimeout
	}
	return StoreTimeout
}

// touch queues a "last used" write at most once per TouchInterval per key.
// It never blocks: if the queue is full the write is skipped.
func (v *Verifier) touch(id string, now, stored time.Time) {
	v.mu.Lock()
	last, ok := v.touched[id]
	if !ok || stored.After(last) {
		last = stored
	}
	if !last.IsZero() && now.Sub(last) < TouchInterval {
		v.mu.Unlock()
		return
	}
	if len(v.touched) >= maxCached {
		clear(v.touched)
	}
	v.touched[id] = now
	v.mu.Unlock()
	select {
	case v.touches <- touch{id: id, at: now}:
	default:
	}
}

func (v *Verifier) writeTouches() {
	defer v.wg.Done()
	write := func(t touch) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := v.store.TouchKey(ctx, t.id, t.at); err != nil {
			v.logger.Warn("could not record key last used", "key_id", t.id, "error", err)
		}
	}
	for {
		select {
		case t := <-v.touches:
			write(t)
		case <-v.done:
			for {
				select {
				case t := <-v.touches:
					write(t)
				default:
					return
				}
			}
		}
	}
}
