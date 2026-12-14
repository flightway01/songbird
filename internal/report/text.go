package report

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Text writes the report for a person.
func (r *Report) Text(out io.Writer) {
	t := &table{}
	plain := func(s string) { t.flush(out); fmt.Fprintln(out, s) }
	defer t.flush(out)

	plain("Songbird usage report")
	plain("=====================")
	if r.Requests == 0 {
		plain("No requests in the period.")
	} else {
		plain(fmt.Sprintf("Period:   %s to %s (%s)", r.First.UTC().Format(time.RFC3339), r.Last.UTC().Format(time.RFC3339), span(r.Last.Sub(r.First))))
	}
	plain(fmt.Sprintf("Requests: %s (%s errors)", num(r.Requests), num(r.Total.Errors)))
	if r.Filtered > 0 {
		plain(fmt.Sprintf("Left out by the filters: %s", num(r.Filtered)))
	}
	if r.BadLines > 0 {
		plain(fmt.Sprintf("Lines that are not route records, skipped: %s (first at %s)", num(r.BadLines), strings.Join(r.BadAt, ", ")))
	}

	usage := func(title string, gs []Group) {
		plain("")
		plain(title)
		t.row("", "requests", "share", "errors", "tokens in", "of which cached", "cache writes", "tokens out")
		for _, g := range gs {
			t.row(g.Name, num(g.Requests), share(g.Requests, r.Requests), num(g.Errors),
				num(g.TokensIn), num(g.CacheRead), num(g.CacheWrite), num(g.TokensOut))
		}
	}
	usage("Where requests went", r.ByWhere)
	usage("By team", r.ByTeam)
	usage("By repo", r.ByRepo)
	usage("By task (and how the task was known: header, rule)", r.ByTask)
	usage("By backend and model", r.ByTarget)

	plain("")
	plain("Speed, per where (ms; percentiles are within " + r.PercentileErr + ")")
	t.row("", "requests", "first byte p50", "first byte p95", "total p50", "total p95")
	for _, l := range r.Latency {
		t.row(l.Where, num(l.Requests), ms(l.FirstByteP50), ms(l.FirstByteP95), ms(l.TotalP50), ms(l.TotalP95))
	}

	count := func(title string, cs []Count, none string) {
		plain("")
		plain(title)
		if len(cs) == 0 {
			plain("  " + none)
			return
		}
		for _, c := range cs {
			t.row(c.Name, num(c.Count))
		}
	}
	count("Errors by class", r.Errors, "none")
	count("Routing table rows that answered", r.TableRows, "none (rules only)")
	count("Rules that answered", r.Rules, "none")
	plain("")
	plain("Conversations")
	t.row("started", num(r.Routing.Conversations))
	t.row("kept on their model", num(r.Routing.Kept))
	t.row("moved to another model", num(r.Routing.Moved))
	t.row("requests that fell back", num(r.Routing.FellBack))

	plain("")
	plain("Cost (" + r.Currency + ")")
	if len(r.Costs) == 0 {
		plain("  no priced requests")
	} else {
		t.row("", "requests", "spend", "at reference")
		for _, c := range r.Costs {
			t.row(c.Target, num(c.Requests), money(c.Spend), refMoney(r, c.Reference))
		}
		t.row("total", num(r.PricedRequests), money(r.Spend), refMoney(r, r.AtReference))
	}
	if len(r.Unpriced) > 0 {
		var n int64
		var names []string
		for _, u := range r.Unpriced {
			n += u.Requests
			names = append(names, fmt.Sprintf("%s (%s)", u.Target, num(u.Requests)))
		}
		plain(fmt.Sprintf("  Unpriced, in no total (requests: %s): %s", num(n), strings.Join(names, ", ")))
	}
	plain("")
	if r.ReferenceName == "" {
		plain("No reference model: no frontier backend in the config has a price (or give --reference backend/model).")
		return
	}
	plain(fmt.Sprintf("Against one reference model, %s, for the same priced requests:", r.ReferenceName))
	plain(fmt.Sprintf("  at the reference   %s", money(r.AtReference)))
	plain(fmt.Sprintf("  actual spend       %s", money(r.Spend)))
	verb := "saved"
	if r.Saved < 0 {
		verb = "extra"
	}
	pct := ""
	if r.AtReference > 0 {
		pct = fmt.Sprintf(" (%.0f%%)", 100*r.Saved/r.AtReference)
	}
	plain(fmt.Sprintf("  %-18s %s%s", verb, money(abs(r.Saved)), pct))
	plain("  Note: " + r.ReferenceNote)
}

// table lines up rows: the first column left, the rest right, indented
// two spaces, two spaces between columns.
type table struct{ rows [][]string }

func (t *table) row(cells ...string) { t.rows = append(t.rows, cells) }

func (t *table) flush(out io.Writer) {
	var widths []int
	for _, r := range t.rows {
		for i, c := range r {
			if i >= len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], utf8.RuneCountInString(c))
		}
	}
	for _, r := range t.rows {
		var b strings.Builder
		for i, c := range r {
			pad := strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c))
			if i == 0 {
				b.WriteString("  " + c + pad)
			} else {
				b.WriteString("  " + pad + c)
			}
		}
		fmt.Fprintln(out, strings.TrimRight(b.String(), " "))
	}
	t.rows = nil
}

func refMoney(r *Report, v float64) string {
	if r.ReferenceName == "" {
		return "-"
	}
	return money(v)
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

func money(f float64) string { return strconv.FormatFloat(f, 'f', 4, 64) }

func ms(v float64) string {
	if v < 0 {
		return "-"
	}
	if v < 10 {
		return strconv.FormatFloat(v, 'f', 1, 64)
	}
	return strconv.FormatFloat(v, 'f', 0, 64)
}

func share(n, total int64) string {
	if total == 0 {
		return "-"
	}
	return strconv.FormatFloat(100*float64(n)/float64(total), 'f', 1, 64) + "%"
}

// num writes n with thousands separators.
func num(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

func span(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%.1f days", d.Hours()/24)
	case d >= time.Hour:
		return fmt.Sprintf("%.1f hours", d.Hours())
	default:
		return d.Round(time.Second).String()
	}
}
