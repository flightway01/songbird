package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/flightway01/songbird/internal/audit"
	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/gateway"
	"github.com/flightway01/songbird/internal/keys"
	"github.com/flightway01/songbird/internal/routing"
	"github.com/flightway01/songbird/internal/store"
)

// getenv reads the documented environment overrides.
var getenv = os.Getenv

// parseFlags parses flags that may come before or after positional
// arguments, and returns the positionals.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func flagExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return ExitOK
	}
	return ExitUsage
}

// loadConfig resolves the path and loads the file, printing every problem.
func loadConfig(name, path string, stderr io.Writer) (*config.Config, bool) {
	p := config.ResolvePath(path, getenv)
	cfg, err := config.Load(p, getenv)
	if err != nil {
		var es config.Errors
		if errors.As(err, &es) {
			fmt.Fprintf(stderr, "songbird %s: %s has %d problem(s):\n", name, p, len(es))
			for _, e := range es {
				fmt.Fprintf(stderr, "  %s\n", e.Error())
			}
		} else {
			fmt.Fprintf(stderr, "songbird %s: %v\n", name, err)
		}
		return nil, false
	}
	return cfg, true
}

// runConfig is `songbird config check [--config FILE]`.
func runConfig(_ context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && isHelp(args[0]) {
		fmt.Fprintln(stdout, "usage: songbird config check [--config FILE]")
		return ExitOK
	}
	if len(args) == 0 || args[0] != "check" {
		fmt.Fprintln(stderr, "usage: songbird config check [--config FILE]")
		return ExitUsage
	}
	fs := newFlagSet("config check", stderr)
	path := fs.String("config", "", "config file (default $"+config.EnvConfig+" or "+config.DefaultPath+")")
	pos, err := parseFlags(fs, args[1:])
	if err != nil {
		return flagExit(err)
	}
	if len(pos) > 0 {
		fmt.Fprintf(stderr, "songbird config check: unexpected argument %q\n", pos[0])
		return ExitUsage
	}
	cfg, ok := loadConfig("config check", *path, stderr)
	if !ok {
		return ExitError
	}
	if _, err := routing.LoadTable(cfg.Routing.TableFile, cfg); err != nil {
		fmt.Fprintf(stderr, "songbird config check: %v\n", err)
		return ExitError
	}
	fmt.Fprintln(stdout, "ok")
	return ExitOK
}

// runServe is `songbird serve [--config FILE]`.
func runServe(ctx context.Context, args []string, _, stderr io.Writer) int {
	fs := newFlagSet("serve", stderr)
	path := fs.String("config", "", "config file (default $"+config.EnvConfig+" or "+config.DefaultPath+")")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(pos) > 0 {
		fmt.Fprintf(stderr, "songbird serve: unexpected argument %q\n", pos[0])
		return ExitUsage
	}
	cfg, ok := loadConfig("serve", *path, stderr)
	if !ok {
		return ExitError
	}
	logger := gateway.NewLogger(stderr, cfg.Log.Level, cfg.Log.Format)
	if err := gateway.Run(ctx, cfg, logger); err != nil {
		logger.Error("gateway stopped", "error", err)
		return ExitError
	}
	return ExitOK
}

const keysUsage = `usage:
  songbird keys create --name NAME [--team TEAM] [--repo REPO] [--expires 90d] [--config FILE | --data-dir DIR]
  songbird keys list [--json] [--config FILE | --data-dir DIR]
  songbird keys create ... --repo REPO --repo-locked   (refuse requests naming another repo)
  songbird keys revoke ID [--config FILE | --data-dir DIR]`

// runKeys is `songbird keys create|list|revoke`.
func runKeys(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, keysUsage)
		return ExitUsage
	}
	if isHelp(args[0]) {
		fmt.Fprintln(stdout, keysUsage)
		return ExitOK
	}
	sub := args[0]
	fs := newFlagSet("keys "+sub, stderr)
	cfgPath := fs.String("config", "", "config file, for its data_dir")
	dataDir := fs.String("data-dir", "", "data directory (instead of --config)")
	var name, team, repo, expires *string
	var asJSON, repoLocked *bool
	switch sub {
	case "create":
		name = fs.String("name", "", "what the key is for (required)")
		team = fs.String("team", "", "team the key belongs to")
		repo = fs.String("repo", "", "default repository hint")
		repoLocked = fs.Bool("repo-locked", false, "refuse requests that name a repo other than --repo")
		expires = fs.String("expires", "", "lifetime such as 90d, 12h or never (default never)")
	case "list":
		asJSON = fs.Bool("json", false, "print as JSON")
	case "revoke":
	default:
		fmt.Fprintf(stderr, "songbird keys: unknown subcommand %q\n%s\n", sub, keysUsage)
		return ExitUsage
	}
	pos, err := parseFlags(fs, args[1:])
	if err != nil {
		return flagExit(err)
	}
	wantPos := 0
	if sub == "revoke" {
		wantPos = 1
	}
	if len(pos) != wantPos {
		fmt.Fprintln(stderr, keysUsage)
		return ExitUsage
	}

	dir := *dataDir
	auditPath := filepath.Join(dir, config.AuditFile)
	if dir == "" {
		cfg, ok := loadConfig("keys "+sub, *cfgPath, stderr)
		if !ok {
			return ExitError
		}
		dir, auditPath = cfg.DataDir, cfg.AuditPath()
	} else if *cfgPath != "" {
		fmt.Fprintln(stderr, "songbird keys: give --config or --data-dir, not both")
		return ExitUsage
	}
	st, err := store.OpenSQLite(ctx, dir)
	if err != nil {
		fmt.Fprintf(stderr, "songbird keys %s: %v\n", sub, err)
		return ExitError
	}
	defer st.Close()
	if sub == "list" {
		return keysList(ctx, st, *asJSON, stdout, stderr)
	}
	al, err := audit.Open(auditPath)
	if err != nil {
		fmt.Fprintf(stderr, "songbird keys %s: refused, %v\n", sub, err)
		return ExitError
	}
	if sub == "create" {
		return keysCreate(ctx, st, al, keys.CreateParams{Name: *name, Team: *team, DefaultRepo: *repo, RepoLocked: *repoLocked}, *expires, stdout, stderr)
	}
	return keysRevoke(ctx, st, al, pos[0], stdout, stderr)
}

func keysCreate(ctx context.Context, st store.Store, al *audit.Log, p keys.CreateParams, expires string, stdout, stderr io.Writer) int {
	if strings.TrimSpace(p.Name) == "" {
		fmt.Fprintln(stderr, "songbird keys create: --name is required")
		return ExitUsage
	}
	ttl, err := keys.ParseTTL(expires)
	if err != nil {
		fmt.Fprintf(stderr, "songbird keys create: %v\n", err)
		return ExitUsage
	}
	p.TTL = ttl
	var full string
	var k keys.Key
	_, err = al.Do(audit.OSUser(), audit.KeyCreated, audit.Target{}, func() (audit.Target, error) {
		var err error
		full, k, err = keys.Create(ctx, st, p, time.Now())
		return audit.Target{Kind: "key", ID: k.ID, Name: p.Name}, err
	})
	if errors.Is(err, audit.ErrNoAudit) && k.ID != "" {
		// Created but not audited: revoke it and never show it.
		st.RevokeKey(ctx, k.ID, time.Now())
		fmt.Fprintf(stderr, "songbird keys create: refused, %v (key %s was revoked again)\n", err, k.ID)
		return ExitError
	}
	if err != nil {
		fmt.Fprintf(stderr, "songbird keys create: %v\n", err)
		return ExitError
	}
	// Only the key goes to stdout, so it can be piped; the note goes to stderr.
	fmt.Fprintln(stdout, full)
	exp := "never expires"
	if !k.Expires.IsZero() {
		exp = "expires " + k.Expires.Format(time.RFC3339)
	}
	fmt.Fprintf(stderr, "created key %s (%s, %s); it is shown only once\n", k.ID, strconv.Quote(p.Name), exp)
	return ExitOK
}

type keyListEntry struct {
	keys.Key
	Status string `json:"status"`
}

func keysList(ctx context.Context, st store.Store, asJSON bool, stdout, stderr io.Writer) int {
	recs, err := st.ListKeys(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "songbird keys list: %v\n", err)
		return ExitError
	}
	now := time.Now()
	list := make([]keyListEntry, 0, len(recs))
	for _, r := range recs {
		k := keys.FromStored(r)
		list = append(list, keyListEntry{Key: k, Status: k.Status(now)})
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(list); err != nil {
			fmt.Fprintf(stderr, "songbird keys list: %v\n", err)
			return ExitError
		}
		return ExitOK
	}
	ts := func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.Format(time.RFC3339)
	}
	// Labels are checked at creation, but rows written by older versions are
	// shown quoted if they hold anything a terminal might act on.
	dash := func(s string) string {
		if s == "" {
			return "-"
		}
		if q := strconv.Quote(s); q[1:len(q)-1] != s || strings.ContainsAny(s, " \t") {
			return q
		}
		return s
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tTEAM\tREPO\tSTATUS\tCREATED\tEXPIRES\tLAST USED")
	for _, e := range list {
		repo := dash(e.DefaultRepo)
		if e.RepoLocked {
			repo += " (locked)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.ID, dash(e.Name), dash(e.Team), repo, e.Status,
			ts(e.Created), ts(e.Expires), ts(e.LastUsed))
	}
	tw.Flush()
	return ExitOK
}

func keysRevoke(ctx context.Context, st store.Store, al *audit.Log, id string, stdout, stderr io.Writer) int {
	if strings.HasPrefix(id, keys.Prefix) {
		fmt.Fprintln(stderr, "songbird keys revoke: pass the key id (from `songbird keys list`), not the whole key")
		return ExitUsage
	}
	if !keys.ValidID(id) {
		fmt.Fprintf(stderr, "songbird keys revoke: %q is not a key id\n", id)
		return ExitUsage
	}
	_, err := al.Do(audit.OSUser(), audit.KeyRevoked, audit.Target{Kind: "key", ID: id}, func() (audit.Target, error) {
		return audit.Target{}, st.RevokeKey(ctx, id, time.Now())
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			fmt.Fprintf(stderr, "songbird keys revoke: no key with id %s\n", id)
			return ExitError
		}
		fmt.Fprintf(stderr, "songbird keys revoke: %v\n", err)
		return ExitError
	}
	fmt.Fprintf(stdout, "revoked %s; running gateways stop accepting it within their key cache window\n", id)
	return ExitOK
}
