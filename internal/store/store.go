// Package store is the gateway's persistent state behind an interface, with a
// SQLite implementation. Phase 5 may add a shared database behind the same
// interface.
package store

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound is returned when a looked-up record does not exist.
var ErrNotFound = errors.New("not found")

// ErrExists is returned when a record with the same id already exists.
var ErrExists = errors.New("already exists")

// Key is a stored API key. It never holds the secret, only its SHA-256.
// Zero times mean "not set". All times are UTC.
type Key struct {
	ID          string
	SecretHash  []byte
	Name        string
	Team        string
	DefaultRepo string
	RepoLocked  bool // requests may not name another repo
	Created     time.Time
	Expires     time.Time
	Revoked     time.Time
	LastUsed    time.Time
}

// Store is everything the gateway persists. More methods arrive with later
// phases.
type Store interface {
	// Ping reports whether storage is reachable.
	Ping(ctx context.Context) error

	// CreateKey stores a new key. ErrExists if the id is taken.
	CreateKey(ctx context.Context, k Key) error
	// GetKey returns one key by id, or ErrNotFound.
	GetKey(ctx context.Context, id string) (Key, error)
	// ListKeys returns every key, oldest first.
	ListKeys(ctx context.Context) ([]Key, error)
	// RevokeKey marks a key revoked at the given time. Revoking an already
	// revoked key keeps the first time. ErrNotFound if there is no such key.
	RevokeKey(ctx context.Context, id string, at time.Time) error
	// TouchKey records that a key was used at the given time.
	TouchKey(ctx context.Context, id string, at time.Time) error

	Close() error
}
