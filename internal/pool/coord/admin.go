package coord

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"time"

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
