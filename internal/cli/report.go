package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/report"
)

const reportUsage = `usage:
  songbird report [--config FILE] [--file FILE]... [--since 7d|TIME] [--until TIME]
                  [--team TEAM] [--repo REPO] [--reference BACKEND/MODEL] [--format text|json]

Reads the route record (log.route_record from --config, or each --file; "-"
is standard input) as a stream and reports where requests went, for whom,
how fast, what failed, how they were routed, and what they cost at
backends[].prices, set against one reference model (default: the frontier
model with the highest output price). The reference figure prices the same
token counts at the reference's prices: an estimate, since models count
tokens differently. Requests with no price are listed, never counted as 0.`

// runReport is `songbird report`.
func runReport(_ context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && isHelp(args[0]) {
		fmt.Fprintln(stdout, reportUsage)
		return ExitOK
	}
	fs := newFlagSet("report", stderr)
	cfgPath := fs.String("config", "", "config file: prices, and log.route_record when no --file is given")
	var files listFlag
	fs.Var(&files, "file", "route record file to read (repeatable; - for standard input)")
	since := fs.String("since", "", "from this time: a duration back from now (24h, 7d) or a time")
	until := fs.String("until", "", "up to this time: a duration back from now or a time")
	team := fs.String("team", "", "only this team")
	repo := fs.String("repo", "", "only this repo")
	ref := fs.String("reference", "", "reference model as backend/model")
	format := fs.String("format", "text", "text or json")
	if subHelp(fs, reportUsage, args, stdout) {
		return ExitOK
	}
	pos, err := parseFlags(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(pos) > 0 || (*format != "text" && *format != "json") {
		fmt.Fprintln(stderr, reportUsage)
		return ExitUsage
	}
	o := report.Options{Team: *team, Repo: *repo, Reference: *ref}
	now := time.Now()
	for _, w := range []struct {
		flag, val string
		dst       *time.Time
	}{{"since", *since, &o.Since}, {"until", *until, &o.Until}} {
		if w.val == "" {
			continue
		}
		if *w.dst, err = parseWhen(w.val, now); err != nil {
			fmt.Fprintf(stderr, "songbird report: --%s: %v\n", w.flag, err)
			return ExitUsage
		}
	}
	// The config gives prices; it is needed for the record's path, and read
	// when named or when the default file is there.
	if *cfgPath != "" || len(files) == 0 || fileExists(config.ResolvePath("", getenv)) {
		cfg, ok := loadConfig("report", *cfgPath, stderr)
		if !ok {
			return ExitError
		}
		o.Config = cfg
		if len(files) == 0 {
			if cfg.Log.RouteRecord == "stdout" {
				fmt.Fprintln(stderr, "songbird report: log.route_record is stdout; give the file it was saved to with --file")
				return ExitUsage
			}
			files = append(files, cfg.Log.RouteRecord)
		}
	}
	var sources []report.Source
	for _, f := range files {
		if f == "-" {
			sources = append(sources, report.Source{Name: "stdin", R: os.Stdin})
			continue
		}
		fh, err := os.Open(f)
		if err != nil {
			fmt.Fprintf(stderr, "songbird report: %v\n", err)
			return ExitError
		}
		defer fh.Close()
		sources = append(sources, report.Source{Name: f, R: fh})
	}
	r, err := report.Build(sources, o)
	if err != nil {
		fmt.Fprintf(stderr, "songbird report: %v\n", err)
		return ExitError
	}
	if *format == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		enc.Encode(r)
		return ExitOK
	}
	r.Text(stdout)
	return ExitOK
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
