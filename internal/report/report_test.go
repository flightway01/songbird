package report

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
)

var update = flag.Bool("update", false, "rewrite the golden files")

const priced = `
backends:
  - {id: local, kind: openai, base_url: "http://127.0.0.1:1/v1", where: own, models: [small]}
  - id: rented
    kind: openai
    base_url: "https://rented.example/v1"
    where: rented
    models: [mid, other]
    prices: {mid: {input_per_mtok: 0.5, output_per_mtok: 1.5}}
  - id: frontier
    kind: anthropic
    base_url: "https://frontier.example"
    where: frontier
    models: [big, bigger]
    prices: {big: {input_per_mtok: 3, output_per_mtok: 15}, bigger: {input_per_mtok: 5, output_per_mtok: 25}}
routing:
  rules:
    - {name: default, match: {model: songbird}, targets: [{backend: local, model: small}]}
`

func testConfig(t testing.TB) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(priced))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func build(t *testing.T, data string, o Options) *Report {
	t.Helper()
	r, err := Build([]Source{{Name: "small.jsonl", R: strings.NewReader(data)}}, o)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestGolden(t *testing.T) {
	t.Parallel()
	data, _ := os.ReadFile("testdata/small.jsonl")
	r := build(t, string(data), Options{Config: testConfig(t)})
	var got bytes.Buffer
	r.Text(&got)
	if *update {
		os.WriteFile("testdata/small.golden", got.Bytes(), 0o600)
	}
	want, _ := os.ReadFile("testdata/small.golden")
	if got.String() != string(want) {
		t.Errorf("report differs from testdata/small.golden (go test -update to accept):\n%s", got.String())
	}
	// The numbers behind it.
	if r.Requests != 7 || r.BadLines != 1 || r.BadAt[0] != "small.jsonl:6" || r.Total.Errors != 2 {
		t.Errorf("requests %d bad %d %v errors %d", r.Requests, r.BadLines, r.BadAt, r.Total.Errors)
	}
	if r.ReferenceName != "frontier/bigger" || r.PricedRequests != 4 {
		t.Errorf("reference %q priced %d", r.ReferenceName, r.PricedRequests)
	}
	// local is own (0); rented mid 5000*0.5+1000*1.5; frontier big 20000*3+2000*15.
	wantSpend := (5000*0.5 + 1000*1.5 + 20000*3 + 2000*15) / 1e6
	wantRef := (float64(10000+12000+20000+5000)*5 + float64(500+700+2000+1000)*25) / 1e6
	if math.Abs(r.Spend-wantSpend) > 1e-9 || math.Abs(r.AtReference-wantRef) > 1e-9 || math.Abs(r.Saved-(wantRef-wantSpend)) > 1e-9 {
		t.Errorf("spend %v (want %v), reference %v (want %v)", r.Spend, wantSpend, r.AtReference, wantRef)
	}
	if len(r.Unpriced) != 1 || r.Unpriced[0].Target != "gone/old" {
		t.Errorf("unpriced %v", r.Unpriced)
	}
	if r.Routing.Conversations != 2 || r.Routing.Kept != 1 || r.Routing.Moved != 1 || r.Routing.FellBack != 1 {
		t.Errorf("routing %+v", r.Routing)
	}
}

func TestFiltersAndReference(t *testing.T) {
	t.Parallel()
	data, _ := os.ReadFile("testdata/small.jsonl")
	cfg := testConfig(t)
	r := build(t, string(data), Options{Config: cfg, Team: "web"})
	if r.Requests != 3 || r.Filtered != 4 {
		t.Errorf("team: %d kept, %d filtered", r.Requests, r.Filtered)
	}
	r = build(t, string(data), Options{Config: cfg, Repo: "payments", Since: time.Date(2026, 12, 1, 9, 1, 0, 0, time.UTC), Until: time.Date(2026, 12, 1, 9, 5, 0, 0, time.UTC)})
	if r.Requests != 1 {
		t.Errorf("repo and window: %d", r.Requests)
	}
	r = build(t, string(data), Options{Config: cfg, Reference: "rented/mid"})
	if r.ReferenceName != "rented/mid" || r.Saved >= 0 {
		t.Errorf("cheaper reference: %q saved %v", r.ReferenceName, r.Saved)
	}
	for _, ref := range []string{"rented/other", "nope/x"} {
		if _, err := Build(nil, Options{Config: cfg, Reference: ref}); err == nil {
			t.Errorf("reference %s accepted", ref)
		}
	}
	// No config: everything is unpriced, nothing is zero.
	r = build(t, string(data), Options{})
	if r.Spend != 0 || len(r.Costs) != 0 || len(r.Unpriced) != 4 || r.ReferenceName != "" {
		t.Errorf("no config: %+v %v", r.Costs, r.Unpriced)
	}
	var out bytes.Buffer
	r.Text(&out)
	if !strings.Contains(out.String(), "Unpriced, in no total (requests: 5)") || !strings.Contains(out.String(), "No reference model") {
		t.Errorf("no config text:\n%s", out.String())
	}
}

func TestBadLinesAreCountedNotFatal(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", MaxLine+100)
	data := "{\n" + long + "\n" + `{"time":"2026-12-01T00:00:00Z","status":200}` + "\n[1]\n" + `{"time":"2026-12-01T00:00:01Z","status":200}` // no final newline
	r := build(t, data, Options{})
	if r.Requests != 2 || r.BadLines != 3 {
		t.Errorf("requests %d, bad %d %v", r.Requests, r.BadLines, r.BadAt)
	}
}

func TestHistogramError(t *testing.T) {
	t.Parallel()
	for _, v := range []int64{1, 7, 95, 1234, 60_000, 3_600_000} {
		var h Histogram
		for range 100 {
			h.Add(v)
		}
		if got := h.Percentile(.5); math.Abs(got-float64(v))/float64(v) > 0.021 {
			t.Errorf("%d ms reported as %.2f", v, got)
		}
	}
	var h Histogram
	for i := range int64(1000) {
		h.Add(i + 1)
	}
	if p := h.Percentile(.95); math.Abs(p-950)/950 > 0.021 {
		t.Errorf("p95 of 1..1000 = %.1f", p)
	}
	if h0 := (&Histogram{}).Percentile(.5); h0 != -1 {
		t.Errorf("empty %v", h0)
	}
	var z Histogram
	z.Add(0)
	if z.Percentile(.5) != 0 {
		t.Error("zero")
	}
}

// gen produces n records without holding them: many teams, repos and
// models, more than MaxGroups of each, so the caps are exercised.
type gen struct {
	n, i int
	buf  bytes.Buffer
}

func (g *gen) Read(p []byte) (int, error) {
	for g.buf.Len() < len(p) && g.i < g.n {
		i := g.i
		fmt.Fprintf(&g.buf, `{"time":"2026-12-01T00:00:%02dZ","team":"t%d","repo":"r%d","task":"build","task_source":"header","rule":"default","backend":"rented","where":"rented","model":"mid","affinity":"kept","status":200,"first_byte_ms":%d,"total_ms":%d,"tokens_in":%d,"tokens_out":%d}`+"\n",
			i%60, i%5000, i%3000, 50+i%400, 500+i%4000, 1000+i%7, 100+i%3)
		g.i++
	}
	if g.buf.Len() == 0 {
		return 0, io.EOF
	}
	return g.buf.Read(p)
}

func heapAfter(t *testing.T, n int) (uint64, *Report) {
	runtime.GC()
	r, err := Build([]Source{{Name: "gen", R: &gen{n: n}}}, Options{Config: testConfig(t)})
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc, r
}

func TestMemoryStaysFlat(t *testing.T) {
	if testing.Short() {
		t.Skip("large input")
	}
	small, rs := heapAfter(t, 20_000)
	large, rl := heapAfter(t, 200_000)
	if rl.Requests != 200_000 || len(rl.ByTeam) != MaxGroups+1 || rl.ByTeam[MaxGroups].Name != Other {
		t.Fatalf("requests %d, teams %d", rl.Requests, len(rl.ByTeam))
	}
	// Ten times the input; what is kept must not grow with it.
	if large > small+8<<20 {
		t.Errorf("heap after 20k records %d MB, after 200k %d MB", small>>20, large>>20)
	}
	runtime.KeepAlive(rs)
	t.Logf("heap after 20k records: %d KB; after 200k: %d KB", small>>10, large>>10)
}
