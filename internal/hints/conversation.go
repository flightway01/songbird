package hints

import (
	"crypto/sha256"
	"encoding/binary"
	"net/http"
	"slices"
)

// SessionHint returns the first present of: one of the session headers (in
// order), metadata.user_id, prompt_cache_key, user; with none, the first
// user message. It is client text, used only inside ConversationKey.
func SessionHint(h http.Header, headers []string, f *Facts) string {
	for _, name := range headers {
		if v := h.Get(name); v != "" {
			if len(v) > MaxHint {
				v = v[:MaxHint]
			}
			return "h:" + v
		}
	}
	switch {
	case f.MetaUser != "":
		return "m:" + f.MetaUser
	case f.CacheKey != "":
		return "c:" + f.CacheKey
	case f.User != "":
		return "u:" + f.User
	}
	return "f:" + f.FirstUser
}

// ConversationKey is the in-memory key of a conversation: a hash of the API
// key's id, the session hint, the system prompt and the sorted tool names.
func ConversationKey(keyID, hint string, f *Facts) [32]byte {
	h := sha256.New()
	part := func(s string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	part(keyID)
	part(hint)
	part(f.System)
	tools := slices.Clone(f.Tools)
	slices.Sort(tools)
	for _, t := range tools {
		part(t)
	}
	var k [32]byte
	h.Sum(k[:0])
	return k
}
