package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/flightway01/songbird/internal/audit"
	"github.com/flightway01/songbird/internal/keys"
)

const auditUsage = `usage:
  songbird audit verify [--config FILE | --file FILE]
  songbird audit list [--since 7d|TIME] [--action ACTION] [--json] [--config FILE | --file FILE]

The audit log (log.audit, default audit.jsonl in the data directory) holds one
line per admin action, each with the hash of the line before it. verify walks
the chain and prints the head hash, or the first line where it breaks (exit 1).
It is tamper-evident, not tamper-proof: compare the head with the "audit log
head" lines the server logs at start and every hour.`

// runAudit is `songbird audit verify|list`.
func runAudit(_ context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, auditUsage)
		return ExitUsage
	}
	if isHelp(args[0]) {
		fmt.Fprintln(stdout, auditUsage)
		return ExitOK
	}
	sub := args[0]
	if sub != "verify" && sub != "list" {
		fmt.Fprintf(stderr, "songbird audit: unknown subcommand %q\n%s\n", sub, auditUsage)
		return ExitUsage
	}
	fs := newFlagSet("audit "+sub, stderr)
	cfgPath := fs.String("config", "", "config file, for log.audit")
	file := fs.String("file", "", "audit log file (instead of --config)")
	var since, action *string
	var asJSON *bool
	if sub == "list" {
		since = fs.String("since", "", "only entries after this: a duration back from now (24h, 7d) or a time (RFC 3339)")
		action = fs.String("action", "", "only this action: "+strings.Join(audit.Actions, ", "))
		asJSON = fs.Bool("json", false, "print entries as JSON lines")
	}
	if subHelp(fs, auditUsage, args[1:], stdout) {
		return ExitOK
	}
	pos, err := parseFlags(fs, args[1:])
	if err != nil {
		return flagExit(err)
	}
	if len(pos) > 0 {
		fmt.Fprintln(stderr, auditUsage)
		return ExitUsage
	}
	path := *file
	if path == "" {
		cfg, ok := loadConfig("audit "+sub, *cfgPath, stderr)
		if !ok {
			return ExitError
		}
		path = cfg.AuditPath()
	} else if *cfgPath != "" {
		fmt.Fprintln(stderr, "songbird audit: give --config or --file, not both")
		return ExitUsage
	}
	f, err := os.Open(path)
	if err != nil {
		fmt.Fprintf(stderr, "songbird audit %s: %v\n", sub, err)
		return ExitError
	}
	defer f.Close()

	if sub == "verify" {
		res, err := audit.Verify(f)
		if err != nil {
			fmt.Fprintf(stderr, "songbird audit verify: %v\n", err)
			return ExitError
		}
		if res.Break != nil {
			fmt.Fprintf(stdout, "broken at %v\n%d entries hold before it\n", res.Break, res.Entries)
			return ExitError
		}
		if res.Entries == 0 {
			fmt.Fprintln(stdout, "ok: empty")
			return ExitOK
		}
		fmt.Fprintf(stdout, "ok: %d entries\nhead seq %d hash %s\n", res.Entries, res.Head.Seq, res.Head.Hash)
		return ExitOK
	}

	var after time.Time
	if *since != "" {
		if after, err = parseWhen(*since, time.Now()); err != nil {
			fmt.Fprintf(stderr, "songbird audit list: --since: %v\n", err)
			return ExitUsage
		}
	}
	if *action != "" && !slices.Contains(audit.Actions, *action) && !slices.Contains(audit.PastActions, *action) {
		fmt.Fprintf(stderr, "songbird audit list: --action must be one of %s\n", strings.Join(audit.Actions, ", "))
		return ExitUsage
	}
	enc := json.NewEncoder(stdout)
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	if !*asJSON {
		fmt.Fprintln(tw, "SEQ\tTIME\tACTOR\tACTION\tTARGET")
	}
	err = audit.Each(f, func(e audit.Entry) bool {
		if e.Time.Before(after) || (*action != "" && e.Action != *action) {
			return true
		}
		if *asJSON {
			enc.Encode(e)
			return true
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", e.Seq, e.Time.Format(time.RFC3339), e.Actor.Kind+":"+e.Actor.Name, e.Action, targetText(e.Target))
		return true
	})
	tw.Flush()
	if err != nil {
		fmt.Fprintf(stderr, "songbird audit list: %v\n", err)
		return ExitError
	}
	return ExitOK
}

func targetText(t audit.Target) string {
	var parts []string
	for _, p := range [][2]string{{"", t.Kind}, {"id=", t.ID}, {"name=", t.Name}, {"sha256=", t.SHA256}, {"", t.Detail}} {
		if p[1] != "" {
			parts = append(parts, p[0]+p[1])
		}
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, " ")
}

// parseWhen reads a time: a duration back from now ("24h", "7d") or an
// RFC 3339 time or date ("2026-12-01").
func parseWhen(s string, now time.Time) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse(time.DateOnly, s); err == nil {
		return t, nil
	}
	d, err := keys.ParseTTL(s)
	if err != nil || d <= 0 {
		return time.Time{}, fmt.Errorf("%q is neither a duration such as 24h or 7d nor a time such as 2026-12-01 or 2026-12-01T09:00:00Z", s)
	}
	return now.Add(-d), nil
}
