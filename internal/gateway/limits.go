package gateway

import (
	"math"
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
