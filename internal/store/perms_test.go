package store

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLoosePermissions(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("modes do not apply")
	}
	dir := filepath.Join(t.TempDir(), "data")
	if got := LoosePermissions(dir); len(got) != 0 {
		t.Errorf("missing dir reported: %v", got)
	}
	s, err := OpenSQLite(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if got := LoosePermissions(dir); len(got) != 0 {
		t.Errorf("fresh dir reported: %v", got)
	}
	os.Chmod(dir, 0o755)
	os.Chmod(filepath.Join(dir, DBFile), 0o644)
	got := LoosePermissions(dir)
	if len(got) != 2 || !strings.Contains(got[0], "0755, looser than 0700") || !strings.Contains(got[1], "0644, looser than 0600") {
		t.Errorf("loose modes: %v", got)
	}
	// Reported, never changed.
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o755 {
		t.Error("mode was changed")
	}
}

func TestRepoLockedStored(t *testing.T) {
	t.Parallel()
	s, err := OpenSQLite(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err := s.CreateKey(ctx, Key{ID: "lockedkey001", SecretHash: []byte{1}, Name: "n", DefaultRepo: "r", RepoLocked: true, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if k, err := s.GetKey(ctx, "lockedkey001"); err != nil || !k.RepoLocked || k.DefaultRepo != "r" {
		t.Errorf("round trip: %+v %v", k, err)
	}
}
