package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flightway01/songbird/internal/pool/wire"
)

// Cache holds model files by SHA-256. Files come from pre-seeded
// directories (used only when their hash matches; never copied or counted
// against the budget) or are fetched from the coordinator with resume and
// checked before use. Fetched files are kept within a disk budget; the
// least recently used file not in use is evicted first.
type Cache struct {
	Dir    string
	Budget int64
	Seeds  []string
	// Fetch opens the model with the given hash from offset on. It answers
	// the full file or, when offset > 0, the rest of it (206).
	Fetch func(ctx context.Context, sha string, offset int64) (*http.Response, error)
	Log   *slog.Logger

	mu       sync.Mutex
	seeded   map[string]string // sha -> path
	inUse    map[string]int
	fetching map[string]chan struct{}
	indexed  bool
}

func (c *Cache) init() {
	if c.inUse == nil {
		c.inUse = map[string]int{}
		c.fetching = map[string]chan struct{}{}
	}
}

// indexSeeds hashes every file in the seed directories once. Links are
// followed, so a seed directory can point at files elsewhere read-only.
func (c *Cache) indexSeeds() {
	if c.indexed {
		return
	}
	c.indexed = true
	c.seeded = map[string]string{}
	for _, dir := range c.Seeds {
		entries, err := os.ReadDir(dir)
		if err != nil {
			c.Log.Warn("agent: seed directory unreadable", "dir", dir, "error", err)
			continue
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			fi, err := os.Stat(p)
			if err != nil || !fi.Mode().IsRegular() {
				continue
			}
			sum, err := hashFile(p)
			if err != nil {
				continue
			}
			c.seeded[sum] = p
		}
	}
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ErrHashMismatch means a file's contents are not the model asked for.
var ErrHashMismatch = errors.New("model file hash does not match")

// Ensure returns a path to the model with this hash, fetching it if
// needed. release must be called when the file is no longer in use.
func (c *Cache) Ensure(ctx context.Context, name, sha string, size int64) (string, func(), error) {
	if !wire.ValidSHA256(sha) {
		return "", nil, errors.New("bad model hash")
	}
	for {
		c.mu.Lock()
		c.init()
		c.indexSeeds()
		if p, ok := c.seeded[sha]; ok {
			c.mu.Unlock()
			return p, func() {}, nil
		}
		if ch, busy := c.fetching[sha]; busy {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return "", nil, ctx.Err()
			case <-ch:
			}
			continue
		}
		final := filepath.Join(c.Dir, sha)
		if _, err := os.Stat(final); err == nil {
			c.inUse[sha]++
			c.mu.Unlock()
			now := time.Now()
			os.Chtimes(final, now, now)
			return final, c.releaser(sha), nil
		}
		ch := make(chan struct{})
		c.fetching[sha] = ch
		c.inUse[sha]++ // so eviction for others cannot take it
		c.mu.Unlock()
		err := c.download(ctx, name, sha, size)
		c.mu.Lock()
		delete(c.fetching, sha)
		close(ch)
		if err != nil {
			c.inUse[sha]--
		}
		c.mu.Unlock()
		if err != nil {
			return "", nil, err
		}
		return final, c.releaser(sha), nil
	}
}

func (c *Cache) releaser(sha string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			c.inUse[sha]--
			c.mu.Unlock()
		})
	}
}

// download fetches into <sha>.partial, resuming from what is there, and
// renames it into place only once the hash matches.
func (c *Cache) download(ctx context.Context, name, sha string, size int64) error {
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return err
	}
	if err := c.makeRoom(size, sha); err != nil {
		return err
	}
	partial := filepath.Join(c.Dir, sha+".partial")
	f, err := os.OpenFile(partial, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	have, err := io.Copy(h, f) // hash what an earlier attempt left
	if err != nil {
		return err
	}
	if size > 0 && have > size {
		f.Truncate(0)
		f.Seek(0, io.SeekStart)
		h.Reset()
		have = 0
	}
	if size <= 0 || have < size {
		if err := c.fetchInto(ctx, f, h, sha, have); err != nil {
			return err
		}
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha {
		f.Close()
		os.Remove(partial)
		return fmt.Errorf("%w: %s", ErrHashMismatch, name)
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(partial, filepath.Join(c.Dir, sha))
}

func (c *Cache) fetchInto(ctx context.Context, f *os.File, h hash.Hash, sha string, offset int64) error {
	if c.Fetch == nil {
		return errors.New("model not in any seed directory and no coordinator to fetch from")
	}
	resp, err := c.Fetch(ctx, sha, offset)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case offset > 0 && resp.StatusCode == http.StatusPartialContent:
	case resp.StatusCode == http.StatusOK:
		if offset > 0 { // the server ignored the range: start over
			if err := f.Truncate(0); err != nil {
				return err
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return err
			}
			h.Reset()
		}
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		return nil // already complete; the hash decides
	default:
		return fmt.Errorf("fetch model: coordinator answered %d", resp.StatusCode)
	}
	_, err = io.Copy(io.MultiWriter(f, h), resp.Body)
	return err
}

// makeRoom evicts least recently used files not in use until need more
// bytes fit in the budget.
func (c *Cache) makeRoom(need int64, keep string) error {
	if c.Budget <= 0 {
		return nil
	}
	if need > c.Budget {
		return fmt.Errorf("model needs %d bytes, more than the cache budget of %d", need, c.Budget)
	}
	entries, err := os.ReadDir(c.Dir)
	if err != nil {
		return err
	}
	type file struct {
		sha  string
		size int64
		used time.Time
	}
	var files []file
	var total int64
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		sha := strings.TrimSuffix(e.Name(), ".partial")
		if sha == keep {
			continue // the file being fetched counts as part of need
		}
		total += fi.Size()
		files = append(files, file{sha: e.Name(), size: fi.Size(), used: fi.ModTime()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].used.Before(files[j].used) })
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, f := range files {
		if total+need <= c.Budget {
			break
		}
		if c.inUse[strings.TrimSuffix(f.sha, ".partial")] > 0 {
			continue
		}
		if os.Remove(filepath.Join(c.Dir, f.sha)) == nil {
			c.Log.Info("agent: evicted model from cache", "sha256", f.sha)
			total -= f.size
		}
	}
	if total+need > c.Budget {
		return fmt.Errorf("cache budget %d bytes cannot fit %d more while other models are in use", c.Budget, need)
	}
	return nil
}
