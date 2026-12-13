package hints

import (
	"bytes"
	"strings"
	"sync"

	"github.com/flightway01/songbird/internal/config"
)

// RepoMatcher recognises configured repos in request text. It is immutable
// and safe for concurrent use.
type RepoMatcher struct {
	repos []repoPattern
}

type repoPattern struct {
	name    string
	paths   [][]string // each a run of path segments
	remotes []string   // lower case
}

// NewRepoMatcher builds a matcher over the configured repos (normalized,
// so every repo has at least one path).
func NewRepoMatcher(repos []config.Repo) *RepoMatcher {
	m := &RepoMatcher{}
	for _, r := range repos {
		p := repoPattern{name: r.Name}
		for _, s := range r.Paths {
			if segs := segments(s); len(segs) > 0 {
				p.paths = append(p.paths, segs)
			}
		}
		for _, s := range r.Remotes {
			p.remotes = append(p.remotes, remoteForm(strings.TrimSpace(s)))
		}
		m.repos = append(m.repos, p)
	}
	return m
}

// Empty reports whether no repos are configured.
func (m *RepoMatcher) Empty() bool { return m == nil || len(m.repos) == 0 }

// Detect looks for the configured repos in texts. A repo matches when one
// of its paths appears as whole consecutive segments of an absolute path
// in a text, or one of its remotes appears in a text. It returns the repo's
// name when exactly one repo matches, and ambiguous when several do.
func (m *RepoMatcher) Detect(texts ...string) (name string, ambiguous bool) {
	if m.Empty() {
		return "", false
	}
	hit := make([]bool, len(m.repos))
	for _, text := range texts {
		if len(text) > MaxText {
			text = text[:MaxText]
		}
		var folded *[]byte
		for i, r := range m.repos {
			if hit[i] || len(r.remotes) == 0 {
				continue
			}
			if folded == nil {
				folded = foldPool.Get().(*[]byte)
				*folded = appendRemoteForm((*folded)[:0], text)
				defer foldPool.Put(folded)
			}
			for _, rm := range r.remotes {
				if bytes.Contains(*folded, []byte(rm)) {
					hit[i] = true
					break
				}
			}
		}
		eachAbsPath(text, func(segs []string) {
			for i, r := range m.repos {
				if hit[i] {
					continue
				}
				for _, p := range r.paths {
					if containsRun(segs, p) {
						hit[i] = true
						break
					}
				}
			}
		})
	}
	n := 0
	for i, h := range hit {
		if h {
			n++
			name = m.repos[i].name
		}
	}
	switch n {
	case 1:
		return name, false
	case 0:
		return "", false
	default:
		return "", true
	}
}

// foldPool holds buffers for remote matching, so a request's text is not
// copied into fresh memory each time.
var foldPool = sync.Pool{New: func() any { b := make([]byte, 0, 16<<10); return &b }}

// remoteForm lower-cases s (ASCII) and writes ':' as '/', so a remote given
// as "github.com/acme/payments" matches both the https form and the ssh
// form "git@github.com:acme/payments.git".
func remoteForm(s string) string { return string(appendRemoteForm(nil, s)) }

func appendRemoteForm(dst []byte, s string) []byte {
	n := len(dst)
	dst = append(dst, s...)
	out := dst[n:]
	for i := range out {
		out[i] = foldTable[out[i]]
	}
	return dst
}

var foldTable = func() (t [256]byte) {
	for i := range t {
		t[i] = byte(i)
	}
	for c := 'A'; c <= 'Z'; c++ {
		t[c] = byte(c + 'a' - 'A')
	}
	t[':'] = '/'
	return t
}()

func segments(p string) []string {
	var out []string
	for _, s := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if s != "" && s != "." {
			out = append(out, s)
		}
	}
	return out
}

func containsRun(segs, run []string) bool {
	for i := 0; i+len(run) <= len(segs); i++ {
		match := true
		for j := range run {
			if segs[i+j] != run[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// eachAbsPath calls f with the segments of each absolute path in text, at
// most MaxPaths of them. An absolute path starts at a boundary (start of
// text, space, quote, bracket, '=', ':' or ',') with "/" (but not "//",
// which is a URL) or a drive letter ("C:\" or "C:/"), and runs to the next
// space, quote, bracket or comma. Trailing punctuation is not part of it.
func eachAbsPath(text string, f func(segs []string)) {
	seen := 0
	for i := 0; i < len(text) && seen < MaxPaths; i++ {
		// Jump to the next '/' or '\', the only bytes a path can hold its
		// first separator in, and look back for where the path starts.
		j := strings.IndexAny(text[i:], `/\`)
		if j < 0 {
			return
		}
		sep := i + j
		i = sep
		start := -1
		switch {
		case text[sep] == '/' && (sep == 0 || boundary(text[sep-1])) && (sep+1 >= len(text) || text[sep+1] != '/'):
			start = sep
		case sep >= 2 && text[sep-1] == ':' && isLetter(text[sep-2]) && (sep == 2 || boundary(text[sep-3])):
			start = sep // a drive letter: C:\ or C:/
		}
		if start < 0 {
			continue
		}
		end := start
		for end < len(text) && !stop(text[end]) {
			end++
		}
		p := strings.TrimRight(text[start:end], ".:;!?")
		i = end
		if segs := segments(p); len(segs) > 0 {
			seen++
			f(segs)
		}
	}
}

func boundary(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '"', '\'', '`', '(', '[', '{', '<', '=', ':', ',':
		return true
	}
	return false
}

func stop(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '"', '\'', '`', ')', ']', '}', '<', '>', ',', '|', '*':
		return true
	}
	return false
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
