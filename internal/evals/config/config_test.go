package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gwconfig "github.com/flightway01/songbird/internal/config"
)

const good = `
data_dir: data
repos:
  - {name: api, path: ../api, lang: go}
endpoints:
  - {id: gw, base_url: "http://127.0.0.1:8080/v1", key_env: SONGBIRD_EVAL_KEY}
models:
  - {name: small, endpoint: gw, call: local/small, where: own}
frontier: {backend: frontier, model: big}
`

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "evals.yaml")
	if err := os.WriteFile(p, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != filepath.Join(dir, "data") || c.Repos[0].Path != filepath.Join(dir, "../api") {
		t.Fatalf("paths: %s %s", c.DataDir, c.Repos[0].Path)
	}
	m, ok := c.Model("small")
	if !ok || m.Target.Backend != "local" || m.Target.Model != "small" {
		t.Fatalf("target from call: %+v", m)
	}
	if c.Bars.MinTasks != 20 || c.Bars.PassRate != 0.8 || c.Bars.LowerBound != 0.6 || c.TimeBudget["build"].D().Seconds() != 120 {
		t.Fatalf("defaults: %+v", c.Bars)
	}
	if _, ok := c.Endpoint("gw"); !ok {
		t.Fatal("endpoint")
	}
	if _, ok := c.Repo("api"); !ok {
		t.Fatal("repo")
	}
}

func TestInvalid(t *testing.T) {
	bad := strings.NewReplacer("lang: go", "lang: cobol", "where: own", "where: moon", "endpoint: gw", "endpoint: nope").Replace(good)
	c, err := Parse([]byte(bad))
	if err != nil {
		t.Fatal(err)
	}
	err = c.Validate()
	for _, want := range []string{"lang", "where", "endpoint"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %s error: %v", want, err)
		}
	}
	if _, err := Parse([]byte("unknown_key: 1\n")); err == nil {
		t.Fatal("unknown key accepted")
	}
	if _, err := Parse(nil); err == nil {
		t.Fatal("empty file accepted")
	}
	c, _ = Parse([]byte(strings.Replace(good, "frontier: {backend: frontier, model: big}", "", 1)))
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "frontier") {
		t.Fatalf("missing frontier: %v", err)
	}
}

func TestExampleFileParses(t *testing.T) {
	c, err := Load(filepath.Join("..", "..", "..", "songbird-evals.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Models) != 2 || c.Models[1].Target.Backend != "hosted" {
		t.Fatalf("%+v", c.Models)
	}
}

// A relative data_dir and repo path, with the config file itself named by a
// relative path, must still come out absolute.
func TestRelativePathsBecomeAbsolute(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "evals.yaml"), []byte(strings.Replace(good, "data_dir: data", "data_dir: ./evals-data", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	c, err := Load("evals.yaml")
	if err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(dir)
	for _, p := range []string{c.DataDir, c.Repos[0].Path} {
		if !filepath.IsAbs(p) {
			t.Fatalf("%q is not absolute", p)
		}
		if r, _ := filepath.EvalSymlinks(filepath.Dir(p)); !strings.HasPrefix(r, filepath.Dir(real)) {
			t.Fatalf("%q is not under the config's directory %q", p, dir)
		}
	}
	if filepath.Base(c.DataDir) != "evals-data" {
		t.Fatalf("data_dir %q", c.DataDir)
	}
}

func TestStarIsNotARepoName(t *testing.T) {
	c, err := Parse([]byte(strings.Replace(good, "name: api", `name: "*"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "wildcard") {
		t.Fatalf("%v", err)
	}
}

func TestPerModelLimits(t *testing.T) {
	c, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if n, d := c.Limits(0, 0); n != c.Run.MaxTokens || d != c.Run.Timeout {
		t.Errorf("defaults: %d %v", n, d)
	}
	if n, d := c.Limits(8192, gwconfig.Duration(time.Minute)); n != 8192 || d.D() != time.Minute {
		t.Errorf("override: %d %v", n, d)
	}
	c.Models[0].MaxTokens = -1
	c.Frontier.Endpoint = "nowhere"
	err = c.Validate()
	if err == nil || !strings.Contains(err.Error(), "must not be negative") || !strings.Contains(err.Error(), "frontier.endpoint") {
		t.Errorf("%v", err)
	}
}

// where: rented was renamed to hosted; the old value is refused and the
// message says what to use.
func TestRentedWasRenamed(t *testing.T) {
	c, err := Parse([]byte(strings.Replace(good, "where: own", "where: rented", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "models[0].where: rented was renamed: use hosted") {
		t.Errorf("rented: %v", err)
	}
	c, _ = Parse([]byte(strings.Replace(good, "where: own", "where: hosted", 1)))
	if err := c.Validate(); err != nil {
		t.Errorf("hosted: %v", err)
	}
}
