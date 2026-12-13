package coord

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/flightway01/songbird/internal/pool/wire"
	"github.com/flightway01/songbird/internal/store"
)

// CreateInvite stores a one-time join token (only its SHA-256) and returns
// the token. approve pre-approves the machine that uses it.
func CreateInvite(ctx context.Context, st store.PoolStore, name string, approve bool, ttl time.Duration, now time.Time) (string, error) {
	var b [32]byte
	rand.Read(b[:])
	token := "sbj_" + base64.RawURLEncoding.EncodeToString(b[:])
	sum := sha256.Sum256([]byte(token))
	err := st.CreateInvite(ctx, store.Invite{TokenHash: sum[:], Name: name, Approve: approve, Created: now, Expires: now.Add(ttl)})
	return token, err
}

// JoinCommand is the command an admin runs on the new machine.
func JoinCommand(addr, token, pin string) string {
	return fmt.Sprintf("songbird agent join --coordinator %s --token %s --pin %s", addr, token, pin)
}

// AddModel registers a model file under name: its size and SHA-256 are
// recorded and the file is linked (never copied) into the pool's model
// store, a hard link when the file system allows it and a symbolic link
// otherwise.
func AddModel(ctx context.Context, st store.PoolStore, dataDir, file, name string, now time.Time) (store.Model, error) {
	if !wire.ValidModelName(name) {
		return store.Model{}, fmt.Errorf("model name %q must be 1 to 64 letters, digits, dots, colons, dashes or underscores", name)
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return store.Model{}, err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	f, err := os.Open(abs)
	if err != nil {
		return store.Model{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return store.Model{}, fmt.Errorf("%s is not a regular file", file)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return store.Model{}, err
	}
	sha := hex.EncodeToString(h.Sum(nil))
	dir := filepath.Join(dataDir, Dir, "models")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return store.Model{}, err
	}
	link := filepath.Join(dir, sha)
	if _, err := os.Lstat(link); err != nil {
		if err := os.Link(abs, link); err != nil {
			if err := os.Symlink(abs, link); err != nil {
				return store.Model{}, fmt.Errorf("link model into the store: %w", err)
			}
		}
	}
	m := store.Model{Name: name, SHA256: sha, Size: fi.Size(), Path: link, Created: now}
	return m, st.PutModel(ctx, m)
}
