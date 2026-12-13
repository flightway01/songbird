package routing

import (
	"strings"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
)

func TestConversationsTTLAndCap(t *testing.T) {
	t.Parallel()
	now := time.Unix(1e9, 0)
	c := NewConversations(time.Minute, 2, func() time.Time { return now })
	k := func(b byte) [32]byte { return [32]byte{b} }
	id, _, found := c.Get(k(1))
	if found || !strings.HasPrefix(id, "conv_") || len(id) != 21 {
		t.Fatalf("first sight: %q %v", id, found)
	}
	c.Put(k(1), id, "a/m")
	if got, tgt, ok := c.Get(k(1)); !ok || got != id || tgt != "a/m" {
		t.Errorf("get: %q %q %v", got, tgt, ok)
	}
	now = now.Add(50 * time.Second)
	c.Get(k(1)) // refreshes
	now = now.Add(50 * time.Second)
	if _, _, ok := c.Get(k(1)); !ok {
		t.Error("a used conversation expired")
	}
	now = now.Add(61 * time.Second)
	if _, _, ok := c.Get(k(1)); ok {
		t.Error("an idle conversation did not expire")
	}
	c.Put(k(1), "conv_1", "a/m")
	c.Put(k(2), "conv_2", "a/m")
	c.Get(k(1)) // 2 is now least recently used
	c.Put(k(3), "conv_3", "a/m")
	if _, _, ok := c.Get(k(2)); ok || c.Len() != 2 {
		t.Errorf("cap: len %d, lru kept %v", c.Len(), ok)
	}
	if a, b := newConversationID(), newConversationID(); a == b {
		t.Error("ids repeat")
	}
}

func TestKeep(t *testing.T) {
	t.Parallel()
	b := func(id string) config.Backend { return config.Backend{ID: id} }
	d := Decision{Fallback: true, Targets: []Target{{b("x"), "1"}, {b("y"), "2"}, {b("z"), "3"}}}
	if !Keep(&d, "z/3") || d.Targets[0].Name() != "z/3" || len(d.Targets) != 3 || d.Targets[1].Name() != "x/1" {
		t.Errorf("keep with fallback: %v", d.Targets)
	}
	d = Decision{Targets: []Target{{b("x"), "1"}, {b("y"), "2"}}}
	if !Keep(&d, "y/2") || len(d.Targets) != 1 || d.Targets[0].Name() != "y/2" {
		t.Errorf("keep without fallback: %v", d.Targets)
	}
	if Keep(&d, "q/9") {
		t.Error("kept a target the rule does not list")
	}
}
