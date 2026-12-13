package tasks

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Source identifies exactly what tasks were built from.
type Source struct {
	Commit string `json:"commit"` // the commit at HEAD
	Prefix string `json:"prefix"` // the repo's directory inside the work tree ("" for the top)
	Tree   string `json:"tree"`   // the git tree of that directory at that commit
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// Resolve finds the commit and tree for the repository directory dir.
func Resolve(dir string) (Source, error) {
	commit, err := git(dir, "rev-parse", "HEAD")
	if err != nil {
		return Source{}, fmt.Errorf("%s is not inside a git work tree with a commit: %w", dir, err)
	}
	prefix, err := git(dir, "rev-parse", "--show-prefix")
	if err != nil {
		return Source{}, err
	}
	prefix = strings.TrimSuffix(prefix, "/")
	tree, err := git(dir, "rev-parse", "HEAD:"+prefix)
	if err != nil {
		return Source{}, err
	}
	return Source{Commit: commit, Prefix: prefix, Tree: tree}, nil
}

// Extract writes the committed tree of src into dst (which must not exist).
// Only regular files and directories are written; links and anything
// pointing outside dst are refused.
func Extract(dir string, src Source, dst string) error {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	// From the top of the work tree: inside a subdirectory, git archive
	// would limit even a tree id to that subdirectory's path.
	top, err := git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	cmd := exec.Command("git", "-C", top, "archive", "--format=tar", src.Tree)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	tr := tar.NewReader(out)
	var werr error
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			werr = err
			break
		}
		name := filepath.Clean(filepath.FromSlash(h.Name))
		if name == "." || filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			continue
		}
		p := filepath.Join(dst, name)
		switch h.Typeflag {
		case tar.TypeDir:
			werr = os.MkdirAll(p, 0o700)
		case tar.TypeReg:
			if werr = os.MkdirAll(filepath.Dir(p), 0o700); werr == nil {
				werr = writeFrom(p, tr, h.FileInfo().Mode()&0o700|0o600)
			}
		}
		if werr != nil {
			break
		}
	}
	_, _ = io.Copy(io.Discard, out)
	if err := cmd.Wait(); err != nil && werr == nil {
		werr = fmt.Errorf("git archive: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return werr
}

func writeFrom(p string, r io.Reader, mode fs.FileMode) error {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// CloneTree copies src to dst (which must not exist). On APFS it uses
// copy-on-write clones, which cost no disk until a file changes.
func CloneTree(src, dst string) error {
	if err := exec.Command("/bin/cp", "-c", "-R", src, dst).Run(); err == nil {
		return nil
	}
	_ = os.RemoveAll(dst)
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		t := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(t, 0o700)
		case d.Type().IsRegular():
			in, err := os.Open(p)
			if err != nil {
				return err
			}
			defer in.Close()
			info, err := d.Info()
			if err != nil {
				return err
			}
			return writeFrom(t, in, info.Mode()&0o700|0o600)
		default:
			return nil
		}
	})
}
