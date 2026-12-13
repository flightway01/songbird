package gateway

import (
	"math"
	"net"
	"net/netip"
	"sync"
	"time"
)

// maxTracked bounds the per-key limiter maps; idle entries are swept first.
const maxTracked = 10000

// rateLimiter is a token bucket per key: capacity perMinute, refilled at
// perMinute per minute. A key may burst up to its whole minute, and over any
// longer stretch averages perMinute.
type rateLimiter struct {
	mu      sync.Mutex
	perSec  float64
	burst   float64
	now     func() time.Time
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newRateLimiter(perMinute int, now func() time.Time) *rateLimiter {
	return &rateLimiter{
		perSec:  float64(perMinute) / 60,
		burst:   float64(perMinute),
		now:     now,
		buckets: map[string]*bucket{},
	}
}

// allow takes one token for id. When none is left it returns how long until
// one will be.
func (l *rateLimiter) allow(id string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.buckets[id]
	if !ok {
		if len(l.buckets) >= maxTracked {
			l.sweep(now)
		}
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[id] = b
	}
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens = math.Min(l.burst, b.tokens+el*l.perSec)
	}
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	wait := time.Duration((1 - b.tokens) / l.perSec * float64(time.Second))
	return false, wait
}

// sweep drops buckets that have refilled completely; they are the same as
// absent ones.
func (l *rateLimiter) sweep(now time.Time) {
	for id, b := range l.buckets {
		if b.tokens+now.Sub(b.last).Seconds()*l.perSec >= l.burst {
			delete(l.buckets, id)
		}
	}
}

// concurrencyLimiter caps in-flight requests per key.
type concurrencyLimiter struct {
	mu  sync.Mutex
	max int
	n   map[string]int
}

func newConcurrencyLimiter(max int) *concurrencyLimiter {
	return &concurrencyLimiter{max: max, n: map[string]int{}}
}

func (c *concurrencyLimiter) acquire(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n[id] >= c.max {
		return false
	}
	c.n[id]++
	return true
}

func (c *concurrencyLimiter) release(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n[id] <= 1 {
		delete(c.n, id)
		return
	}
	c.n[id]--
}

// authThrottle limits failed authentication per remote address with a token
// bucket: an address may fail burst times at once and regains perMinute
// failures a minute. While its bucket is empty, every request from it is
// refused before the key is looked at. Only failures take tokens, so a
// client with a good key is never slowed by its own traffic.
//
// Memory is bounded: at most maxTracked addresses are held. When the map is
// full, addresses whose buckets have refilled are dropped first, then
// arbitrary others, so a flood of new addresses can at worst forget an old
// one; it can never grow the map.
type authThrottle struct {
	mu      sync.Mutex
	perSec  float64
	burst   float64
	max     int
	now     func() time.Time
	buckets map[string]*bucket
}

func newAuthThrottle(perMinute int, now func() time.Time) *authThrottle {
	if perMinute <= 0 {
		return nil
	}
	return &authThrottle{
		perSec:  float64(perMinute) / 60,
		burst:   float64(perMinute),
		max:     maxTracked,
		now:     now,
		buckets: map[string]*bucket{},
	}
}

// blocked reports whether addr has no failures left, and how long until it
// has one. A nil throttle blocks nothing.
func (t *authThrottle) blocked(addr string) (bool, time.Duration) {
	if t == nil {
		return false, 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	b, ok := t.buckets[addr]
	if !ok {
		return false, 0
	}
	t.refill(b, t.now())
	if b.tokens >= 1 {
		return false, 0
	}
	return true, time.Duration((1 - b.tokens) / t.perSec * float64(time.Second))
}

// fail takes one token from addr.
func (t *authThrottle) fail(addr string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	b, ok := t.buckets[addr]
	if !ok {
		if len(t.buckets) >= t.max {
			t.evict(now)
		}
		b = &bucket{tokens: t.burst, last: now}
		t.buckets[addr] = b
	}
	t.refill(b, now)
	b.tokens = math.Max(0, b.tokens-1)
}

func (t *authThrottle) refill(b *bucket, now time.Time) {
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens = math.Min(t.burst, b.tokens+el*t.perSec)
	}
	b.last = now
}

// evict makes room for at least a tenth of max new addresses.
func (t *authThrottle) evict(now time.Time) {
	for a, b := range t.buckets {
		if b.tokens+now.Sub(b.last).Seconds()*t.perSec >= t.burst {
			delete(t.buckets, a)
		}
	}
	for a := range t.buckets {
		if len(t.buckets) < t.max-t.max/10 {
			break
		}
		delete(t.buckets, a)
	}
}

func (t *authThrottle) size() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.buckets)
}

// remoteKey is the throttle key for a request: the connection's own remote
// address, never a forwarded-for header. An IPv6 address is reduced to its
// /64, the block one host usually controls.
func remoteKey(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	ip = ip.Unmap()
	if ip.Is6() {
		p, _ := ip.Prefix(64)
		return p.String()
	}
	return ip.String()
}
