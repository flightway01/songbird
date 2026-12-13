package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func open(t *testing.T, dir string) *SQLite {
	t.Helper()
	s, err := OpenSQLite(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestOpenCreatesPrivateFilesAndMigrates(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "data")
	s := open(t, dir)
	ctx := context.Background()

	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, DBFile): 0o600} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", filepath.Base(path), got, want)
		}
	}
	var mode string
	if err := s.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q, %v; want wal", mode, err)
	}
	var busy int
	if err := s.db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busy); err != nil || busy <= 0 {
		t.Errorf("busy_timeout = %d, %v", busy, err)
	}
	files, _ := migrationFS.ReadDir("migrations")
	want := len(files)
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil || n != want || want < 2 {
		t.Errorf("schema_migrations rows = %d, %v", n, err)
	}
	if err := s.Ping(ctx); err != nil {
		t.Error(err)
	}
	s.Close()

	// Reopening applies nothing twice.
	s2 := open(t, dir)
	if err := s2.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil || n != want {
		t.Errorf("after reopen schema_migrations rows = %d, %v", n, err)
	}
}

func TestKeys(t *testing.T) {
	t.Parallel()
	s := open(t, t.TempDir())
	ctx := context.Background()
	loc := time.FixedZone("x", 3*3600)
	created := time.Date(2026, 12, 1, 10, 0, 0, 123, loc)
	k := Key{ID: "abc", SecretHash: []byte{1, 2, 3}, Name: "n", Team: "t", DefaultRepo: "r",
		Created: created, Expires: created.Add(time.Hour)}
	if err := s.CreateKey(ctx, k); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateKey(ctx, k); !errors.Is(err, ErrExists) {
		t.Errorf("duplicate create: %v, want ErrExists", err)
	}
	got, err := s.GetKey(ctx, "abc")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Created.Equal(created) || got.Created.Location() != time.UTC || !got.Expires.Equal(k.Expires) ||
		!got.Revoked.IsZero() || !got.LastUsed.IsZero() || string(got.SecretHash) != "\x01\x02\x03" || got.DefaultRepo != "r" {
		t.Errorf("round trip: %+v", got)
	}
	if _, err := s.GetKey(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetKey missing: %v", err)
	}

	// Sorting: a key created earlier in the same second comes first.
	k2 := Key{ID: "def", SecretHash: []byte{4}, Name: "n2", Created: created.Add(-time.Nanosecond * 100)}
	if err := s.CreateKey(ctx, k2); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListKeys(ctx)
	if err != nil || len(list) != 2 || list[0].ID != "def" {
		t.Fatalf("ListKeys = %+v, %v", list, err)
	}

	at := created.Add(time.Minute)
	if err := s.RevokeKey(ctx, "abc", at); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeKey(ctx, "abc", at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeKey(ctx, "nope", at); !errors.Is(err, ErrNotFound) {
		t.Errorf("RevokeKey missing: %v", err)
	}
	if err := s.TouchKey(ctx, "abc", at); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetKey(ctx, "abc")
	if !got.Revoked.Equal(at) || !got.LastUsed.Equal(at) {
		t.Errorf("revoked/last used: %+v", got)
	}
}

func TestOpenFailsOnUnwritableDir(t *testing.T) {
	t.Parallel()
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSQLite(context.Background(), filepath.Join(f, "sub")); err == nil {
		t.Error("opened a data dir under a regular file")
	}
}
