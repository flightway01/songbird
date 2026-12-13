package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

// LoosePermissions reports, one line each, the parts of an existing data
// directory that are open to other users: the directory itself if its mode
// is looser than 0700, and the database and its -wal and -shm files if
// looser than 0600. It never changes a mode; fixing them is the operator's
// call. Missing files are not reported. On Windows modes do not apply and
// nothing is reported.
func LoosePermissions(dataDir string) []string {
	if runtime.GOOS == "windows" {
		return nil
	}
	var out []string
	check := func(path string, want fs.FileMode) {
		fi, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		if err != nil {
			out = append(out, fmt.Sprintf("%s: cannot check permissions: %v", path, err))
			return
		}
		if got := fi.Mode().Perm(); got&^want != 0 {
			out = append(out, fmt.Sprintf("%s has mode %04o, looser than %04o; other users may read API key hashes (chmod %04o %s)", path, got, want, want, path))
		}
	}
	check(dataDir, 0o700)
	db := filepath.Join(dataDir, DBFile)
	for _, p := range []string{db, db + "-wal", db + "-shm"} {
		check(p, 0o600)
	}
	return out
}
