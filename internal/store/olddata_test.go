package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// earlierSchema is what versions before 14 December 2026 also created, as
// migration 10. Nothing reads these tables now; a database that has them
// must still open and work, and they are left as they are.
const earlierSchema = `
CREATE TABLE pool_invites (token_hash BLOB PRIMARY KEY, name TEXT NOT NULL DEFAULT '', approve INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL, expires_at TEXT NOT NULL, used_at TEXT, used_by TEXT NOT NULL DEFAULT '');
CREATE TABLE pool_machines (id TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', hostname TEXT NOT NULL DEFAULT '',
    class TEXT NOT NULL DEFAULT 'server', status TEXT NOT NULL, created_at TEXT NOT NULL, approved_at TEXT,
    revoked_at TEXT, cert_serial TEXT NOT NULL DEFAULT '', cert_expires TEXT, last_seen TEXT);
CREATE TABLE pool_models (name TEXT PRIMARY KEY, sha256 TEXT NOT NULL, size INTEGER NOT NULL, path TEXT NOT NULL,
    created_at TEXT NOT NULL);
INSERT INTO pool_machines (id, status, created_at) VALUES ('m1', 'approved', '2026-12-01T00:00:00Z');
INSERT INTO schema_migrations (version, name, applied_at) VALUES (10, '0010_pool.sql', '2026-12-01T00:00:00Z');
`

func TestEarlierDataDirectoryOpens(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "data")
	ctx := context.Background()
	s := open(t, dir)
	if _, err := s.db.ExecContext(ctx, earlierSchema); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateKey(ctx, Key{ID: "old", SecretHash: []byte{1}, Name: "n", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2 := open(t, dir)
	if _, err := s2.GetKey(ctx, "old"); err != nil {
		t.Errorf("a key from the earlier data directory: %v", err)
	}
	if err := s2.CreateKey(ctx, Key{ID: "new", SecretHash: []byte{2}, Name: "n", Created: time.Now()}); err != nil {
		t.Errorf("a new key: %v", err)
	}
	var n int
	if err := s2.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_machines`).Scan(&n); err != nil || n != 1 {
		t.Errorf("the earlier tables were not left in place: %d rows, %v", n, err)
	}
}
