package routing

import (
	"container/list"
	"crypto/rand"
	"sync"
	"time"
)

// Affinity outcomes, as the route record and the x-songbird-affinity header
// carry them.
const (
	AffinityNew   = "new"   // first routed request of the conversation
	AffinityKept  = "kept"  // went to the target the conversation started on
	AffinityMoved = "moved" // that target was no longer allowed or was resting
)

// Conversations remembers which target each conversation is on, in memory
// only, in this process. Idle entries expire after the TTL; past the cap
// the least recently used are dropped. Safe for concurrent use.
type Conversations struct {
	ttl time.Duration
	max int
	now func() time.Time

	mu sync.Mutex
	ll *list.List // front is most recently used
	m  map[[32]byte]*list.Element
}

type conversation struct {
	key    [32]byte
	id     string
	target string
	seen   time.Time
}

// NewConversations makes an empty map. now is time.Now when nil.
func NewConversations(ttl time.Duration, max int, now func() time.Time) *Conversations {
	if now == nil {
		now = time.Now
	}
	return &Conversations{ttl: ttl, max: max, now: now, ll: list.New(), m: map[[32]byte]*list.Element{}}
}

// Get returns the conversation's id and target, refreshing it, or a new
// random id and "" when the conversation is unknown or expired.
func (c *Conversations) Get(k [32]byte) (id, target string, found bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[k]; ok {
		cv := e.Value.(*conversation)
		if c.now().Sub(cv.seen) <= c.ttl {
			cv.seen = c.now()
			c.ll.MoveToFront(e)
			return cv.id, cv.target, true
		}
		c.ll.Remove(e)
		delete(c.m, k)
	}
	return newConversationID(), "", false
}

// Put stores the target a conversation is on.
func (c *Conversations) Put(k [32]byte, id, target string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if e, ok := c.m[k]; ok {
		cv := e.Value.(*conversation)
		cv.id, cv.target, cv.seen = id, target, now
		c.ll.MoveToFront(e)
		return
	}
	c.m[k] = c.ll.PushFront(&conversation{key: k, id: id, target: target, seen: now})
	// Drop the expired from the back, then the least recently used past
	// the cap.
	for back := c.ll.Back(); back != nil; back = c.ll.Back() {
		cv := back.Value.(*conversation)
		if c.ll.Len() <= c.max && now.Sub(cv.seen) <= c.ttl {
			break
		}
		c.ll.Remove(back)
		delete(c.m, cv.key)
	}
}

// Len is the number of conversations held.
func (c *Conversations) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}

// newConversationID is random, never derived from anything a client sent.
func newConversationID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	var b [16]byte
	rand.Read(b[:])
	out := make([]byte, 0, 21)
	out = append(out, "conv_"...)
	for _, x := range b {
		out = append(out, alphabet[x&31])
	}
	return string(out)
}

// Keep puts target first in d when the rule lists it, keeping the others
// behind it only when the rule allows fallback. It reports whether it did.
func Keep(d *Decision, target string) bool {
	idx := -1
	for i, t := range d.Targets {
		if t.Name() == target {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	targets := []Target{d.Targets[idx]}
	if d.Fallback {
		for i, t := range d.Targets {
			if i != idx {
				targets = append(targets, t)
			}
		}
	}
	d.Targets = targets
	return true
}
