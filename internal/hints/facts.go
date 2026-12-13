// Package hints works out, from a request the gateway has already accepted,
// what routing may use when the client sent no hint headers: which
// configured repo the request is about, which task kind it is, and which
// conversation it belongs to.
//
// Everything read here stays in memory for the length of the request.
// Nothing taken from the system prompt, the messages or a session hint is
// logged, recorded or returned to the client: the results are configured
// names, fixed words, or a hash. Every scan is bounded (MaxText, MaxPaths,
// MaxTools, MaxHint).
package hints

import (
	"github.com/flightway01/songbird/internal/backend"
)

// Bounds on what is read from one request.
const (
	// MaxText is how much of the system prompt, and of the first user
	// message, is read.
	MaxText = 64 << 10
	// MaxPaths is how many absolute paths are examined in each text.
	MaxPaths = 256
	// MaxTools is how many tool names are read.
	MaxTools = 512
	// MaxHint is how much of a session hint is read.
	MaxHint = 4 << 10
	// maxMessages is how many messages are walked looking for the first
	// user message.
	maxMessages = 64
)

// Facts are what one request offers for routing. They hold client text and
// must never be logged or recorded.
type Facts struct {
	System    string   // the system prompt, at most MaxText bytes
	FirstUser string   // the text of the first user message, at most MaxText bytes
	Tools     []string // tool names offered, at most MaxTools
	// MetaUser, CacheKey and User are the session hints a body may carry:
	// metadata.user_id (Anthropic style), prompt_cache_key and user (OpenAI
	// style).
	MetaUser, CacheKey, User string
}

// HasTools reports whether the request offers any tool.
func (f *Facts) HasTools() bool { return len(f.Tools) > 0 }

// Extract reads the facts from a parsed body. It understands both
// protocols: a top-level system (string or text blocks), and system or
// developer messages before the first user message.
func Extract(b *backend.Body) Facts {
	var f Facts
	var sys []byte
	appendText(&sys, b.Field("system"))
	n := 0
	eachElement(b.Field("messages"), func(m []byte) bool {
		n++
		var role string
		var content []byte
		eachMember(m, func(k string, v []byte) bool {
			switch k {
			case "role":
				role = stringPrefix(v, 32)
			case "content":
				content = v
			}
			return true
		})
		switch role {
		case "system", "developer":
			appendText(&sys, content)
		case "user":
			var u []byte
			appendText(&u, content)
			f.FirstUser = string(u)
			return false
		}
		return n < maxMessages
	})
	f.System = string(sys)
	eachElement(b.Field("tools"), func(t []byte) bool {
		name := stringPrefix(member(t, "name"), 128)
		if name == "" {
			name = stringPrefix(member(member(t, "function"), "name"), 128)
		}
		if name != "" {
			f.Tools = append(f.Tools, name)
		}
		return len(f.Tools) < MaxTools
	})
	f.MetaUser = stringPrefix(member(b.Field("metadata"), "user_id"), MaxHint)
	f.CacheKey = stringPrefix(b.Field("prompt_cache_key"), MaxHint)
	f.User = stringPrefix(b.Field("user"), MaxHint)
	return f
}

// appendText adds the text of a content value (a string, or an array of
// blocks or parts with a "text" field) to dst, up to MaxText bytes in all.
func appendText(dst *[]byte, v []byte) {
	room := MaxText - len(*dst)
	if room <= 0 || len(v) == 0 {
		return
	}
	add := func(raw []byte) {
		if len(*dst) > 0 && len(*dst) < MaxText {
			*dst = append(*dst, '\n')
		}
		*dst = appendStringPrefix(*dst, raw, MaxText-len(*dst))
	}
	if v[0] == '"' {
		add(v)
		return
	}
	eachElement(v, func(block []byte) bool {
		if t := member(block, "text"); t != nil {
			add(t)
		}
		return len(*dst) < MaxText
	})
}
