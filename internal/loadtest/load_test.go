//go:build load

package loadtest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/gateway"
	"github.com/flightway01/songbird/internal/keys"
	"github.com/flightway01/songbird/internal/store"
)

// Settings, each overridable from the environment.
var (
	levels      = envInts("LOAD_LEVELS", []int{100, 500, 1000})
	numKeys     = envInt("LOAD_KEYS", 100)
	tokens      = envInt("LOAD_TOKENS", 20)
	tokenGap    = time.Duration(envInt("LOAD_TOKEN_MS", 10)) * time.Millisecond
	firstDelay  = time.Duration(envInt("LOAD_FIRST_MS", 20)) * time.Millisecond
	standinAddr = envStr("LOAD_STANDIN_ADDR", "127.0.0.1:18150")
	gatewayAddr = envStr("LOAD_GATEWAY_ADDR", "127.0.0.1:18151")
	statsAddr   = envStr("LOAD_STATS_ADDR", "127.0.0.1:18152")
)

const childEnv = "SONGBIRD_LOAD_CHILD"

func TestMain(m *testing.M) {
	if os.Getenv(childEnv) != "" {
		os.Exit(child())
	}
	os.Exit(m.Run())
}

// child runs the gateway and a small stats listener on another port.
func child() int {
	cfg, err := config.Load(os.Getenv("SONGBIRD_LOAD_CONFIG"), os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	go http.ListenAndServe(statsAddr, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		runtime.GC()
		json.NewEncoder(w).Encode(map[string]int64{"goroutines": int64(runtime.NumGoroutine()), "maxrss": maxRSS()})
	}))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := gateway.Run(ctx, cfg, gateway.NewLogger(os.Stderr, "warn", "json")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// maxRSS is the process's peak resident memory in bytes.
func maxRSS() int64 {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	if runtime.GOOS == "darwin" {
		return int64(ru.Maxrss) // bytes on macOS
	}
	return int64(ru.Maxrss) * 1024 // KiB on Linux
}

// standin streams tokens at a fixed rate, OpenAI style. Each token is sent
// at a fixed time after the request arrived, so the timer's oversleeping
// does not add up over the stream.
func standin(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	io.Copy(io.Discard, r.Body)
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	w.WriteHeader(200)
	rc.Flush()
	for i := range tokens {
		time.Sleep(time.Until(start.Add(firstDelay + time.Duration(i)*tokenGap)))
		fmt.Fprintf(w, "data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"t%d \"}}]}\n\n", i)
		if rc.Flush() != nil {
			return
		}
	}
	fmt.Fprintf(w, "data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	fmt.Fprintf(w, "data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":%d}}\n\ndata: [DONE]\n\n", tokens)
	rc.Flush()
}

type result struct {
	ok          bool
	ttfb, total time.Duration
}

// shoot sends n requests at once and waits for all of them.
func shoot(client *http.Client, n int, mk func(i int) *http.Request, done func(i int, body []byte) bool) []result {
	out := make([]result, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := mk(i)
			<-start
			t0 := time.Now()
			res, err := client.Do(req)
			if err != nil {
				return
			}
			defer res.Body.Close()
			br := bufio.NewReader(res.Body)
			first, err := br.Peek(1)
			ttfb := time.Since(t0)
			if err != nil || len(first) == 0 {
				return
			}
			body, err := io.ReadAll(br)
			out[i] = result{ok: err == nil && res.StatusCode == 200 && done(i, body), ttfb: ttfb, total: time.Since(t0)}
		}()
	}
	close(start)
	wg.Wait()
	return out
}

func pct(rs []result, f func(result) time.Duration, p float64) time.Duration {
	var d []time.Duration
	for _, r := range rs {
		if r.ok {
			d = append(d, f(r))
		}
	}
	if len(d) == 0 {
		return 0
	}
	slices.Sort(d)
	return d[min(len(d)-1, int(float64(len(d))*p))]
}

func stats(t *testing.T) map[string]int64 {
	res, err := http.Get("http://" + statsAddr)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	defer res.Body.Close()
	var m map[string]int64
	json.NewDecoder(res.Body).Decode(&m)
	return m
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	// The stand-in backend.
	ln, err := net.Listen("tcp", standinAddr)
	if err != nil {
		t.Fatal(err)
	}
	sv := &http.Server{Handler: http.HandlerFunc(standin)}
	go sv.Serve(ln)
	defer sv.Close()

	cfgPath := filepath.Join(dir, "songbird.yaml")
	os.WriteFile(cfgPath, []byte(fmt.Sprintf(`server: {listen: %q}
data_dir: %q
log: {level: warn, route_record: %q}
backends:
  - {id: standin, kind: openai, base_url: "http://%s/v1", where: own, models: [m]}
routing:
  rules:
    - {name: default, match: {model: songbird}, targets: [{backend: standin, model: m}], reason: "load test"}
`, gatewayAddr, filepath.Join(dir, "data"), filepath.Join(dir, "records.jsonl"), standinAddr)+hintConfig()), 0o600)

	// Keys, generated at run time; enough that no key passes its limits.
	st, err := store.OpenSQLite(context.Background(), filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	var keyList []string
	for i := range numKeys {
		k, _, err := keys.Create(context.Background(), st, keys.CreateParams{Name: "load" + strconv.Itoa(i)}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		keyList = append(keyList, k)
	}
	st.Close()

	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), childEnv+"=1", "SONGBIRD_LOAD_CONFIG="+cfgPath)
	var childErr bytes.Buffer
	cmd.Stderr = &childErr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Signal(syscall.SIGTERM)
		cmd.Wait()
		if s := childErr.String(); strings.Contains(s, `"level":"ERROR"`) {
			t.Logf("gateway errors:\n%s", s)
		}
	}()
	for i := 0; ; i++ {
		if res, err := http.Get("http://" + gatewayAddr + "/readyz"); err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				break
			}
		}
		if i > 100 {
			t.Fatalf("gateway did not start: %s", childErr.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	tr := &http.Transport{MaxIdleConnsPerHost: 2000, DisableCompression: true}
	client := &http.Client{Transport: tr}
	defer tr.CloseIdleConnections()
	direct := func(i int) *http.Request {
		r, _ := http.NewRequest("POST", "http://"+standinAddr+"/v1/chat/completions", bytes.NewReader(oaRequest("m", i)))
		return r
	}
	through := func(i int) *http.Request {
		var r *http.Request
		if i%2 == 0 {
			r, _ = http.NewRequest("POST", "http://"+gatewayAddr+"/v1/chat/completions", bytes.NewReader(oaRequest("songbird", i)))
		} else {
			r, _ = http.NewRequest("POST", "http://"+gatewayAddr+"/v1/messages", bytes.NewReader(anRequest(i)))
		}
		r.Header.Set("Authorization", "Bearer "+keyList[i%len(keyList)])
		return r
	}
	complete := func(i int, b []byte) bool {
		return bytes.HasSuffix(b, []byte("data: [DONE]\n\n")) || bytes.HasSuffix(b, []byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
	}

	// Warm up connections and code paths.
	shoot(client, 50, through, complete)
	shoot(client, 50, direct, complete)
	tr.CloseIdleConnections()
	time.Sleep(time.Second)

	const runs = 3
	ms := func(d time.Duration) string { return strconv.FormatFloat(float64(d.Microseconds())/1000, 'f', 1, 64) }
	// spread shows the median of the runs, with the lowest and highest.
	spread := func(v []time.Duration) string {
		v = slices.Clone(v)
		slices.Sort(v)
		return fmt.Sprintf("%s (%s..%s)", ms(v[len(v)/2]), ms(v[0]), ms(v[len(v)-1]))
	}
	ttfb := func(r result) time.Duration { return r.ttfb }
	total := func(r result) time.Duration { return r.total }
	var table strings.Builder
	fmt.Fprintf(&table, "\nclient, gateway and stand-in all ran on this one machine and shared its CPU and network stack.\n")
	fmt.Fprintf(&table, "stand-in: first token after %v, then %d tokens %v apart; %d keys; default limits; %d runs per level,\n", firstDelay, tokens, tokenGap, numKeys, runs)
	fmt.Fprintf(&table, "each after a warm-up; times are gateway minus direct, in ms: median of the runs (lowest..highest).\n\n")
	fmt.Fprintf(&table, "%-5s %-12s %6s %6s | %-24s %-24s | %-24s %-24s | %8s | %s\n", "conc", "mode", "ok", "failed",
		"added TTFB p50", "added TTFB p99", "added total p50", "added total p99", "peak RSS", "goroutines before/after")
	for _, n := range levels {
		tr.CloseIdleConnections()
		time.Sleep(time.Second)
		before := stats(t)["goroutines"]
		// Warm n connections on each path, so both measurements reuse
		// connections and the difference is the gateway's own work.
		shoot(client, n, direct, complete)
		shoot(client, n, through, complete)
		type agg struct {
			ok, failed             int
			t50, t99, tot50, tot99 []time.Duration
		}
		modes := map[string]*agg{"passthrough": {}, "translated": {}}
		var direct50, direct99 []time.Duration
		for range runs {
			base := shoot(client, n, direct, complete)
			gw := shoot(client, n, through, complete)
			direct50 = append(direct50, pct(base, ttfb, .5))
			direct99 = append(direct99, pct(base, ttfb, .99))
			for mode, a := range modes {
				var rs []result
				for i, r := range gw {
					if (i%2 == 0) == (mode == "passthrough") {
						rs = append(rs, r)
					}
				}
				for _, r := range rs {
					if r.ok {
						a.ok++
					} else {
						a.failed++
					}
				}
				a.t50 = append(a.t50, pct(rs, ttfb, .5)-pct(base, ttfb, .5))
				a.t99 = append(a.t99, pct(rs, ttfb, .99)-pct(base, ttfb, .99))
				a.tot50 = append(a.tot50, pct(rs, total, .5)-pct(base, total, .5))
				a.tot99 = append(a.tot99, pct(rs, total, .99)-pct(base, total, .99))
			}
		}
		tr.CloseIdleConnections()
		time.Sleep(2 * time.Second) // let finished connections close
		after := stats(t)
		for _, mode := range []string{"passthrough", "translated"} {
			a := modes[mode]
			fmt.Fprintf(&table, "%-5d %-12s %6d %6d | %-24s %-24s | %-24s %-24s | %5d MB | %d / %d\n", n, mode, a.ok, a.failed,
				spread(a.t50), spread(a.t99), spread(a.tot50), spread(a.tot99), after["maxrss"]>>20, before, after["goroutines"])
		}
		fmt.Fprintf(&table, "%-5d %-12s direct TTFB p50 %s, p99 %s\n", n, "(direct)", spread(direct50), spread(direct99))
	}
	fmt.Println(table.String())
}

// hintConfig adds repos and a classify rule, so the gateway reads every
// request's system prompt, first message and tools. LOAD_HINTS=0 leaves
// them out (for a gateway built before they existed).
func hintConfig() string {
	if os.Getenv("LOAD_HINTS") == "0" {
		return ""
	}
	return `repos:
  - {name: payments, paths: [payments-api], remotes: [github.com/example/payments-api]}
  - {name: web, paths: [work/web]}
classify:
  rules:
    - {name: read-only, task: research, match: {has_tools: true, tools_none: [Edit, Write, Bash]}}
`
}

// A request shaped like a coding tool's: a system prompt of about 12 KB
// naming the working folder, a dozen tools with schemas, and a few turns.
// Each key is one conversation.
var (
	loadSystem = "You are a coding assistant.\n" + strings.Repeat("Follow the project's conventions and keep changes small. ", 200) +
		"\nWorking directory: /home/dev/src/payments-api\nIs a git repository: true\n"
	loadTools = []string{"Read", "Grep", "Glob", "Edit", "Write", "Bash", "WebFetch", "TodoWrite", "Task", "NotebookEdit", "LS", "MultiEdit"}
	loadTurns = []string{"Please add a retry to the payment client.", "Here is the file.", "Run the tests too."}
)

func oaRequest(model string, i int) []byte {
	msgs := []map[string]any{{"role": "system", "content": loadSystem}}
	for j, t := range loadTurns {
		role := "user"
		if j%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, map[string]any{"role": role, "content": t})
	}
	var tools []map[string]any
	for _, n := range loadTools {
		tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": n, "description": "tool " + n,
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}, "text": map[string]any{"type": "string"}}}}})
	}
	b, _ := json.Marshal(map[string]any{"model": model, "stream": true, "stream_options": map[string]any{"include_usage": true},
		"user": "load-" + strconv.Itoa(i%numKeys), "messages": msgs, "tools": tools})
	return b
}

func anRequest(i int) []byte {
	var msgs []map[string]any
	for j, t := range loadTurns {
		role := "user"
		if j%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, map[string]any{"role": role, "content": []map[string]any{{"type": "text", "text": t}}})
	}
	var tools []map[string]any
	for _, n := range loadTools {
		tools = append(tools, map[string]any{"name": n, "description": "tool " + n,
			"input_schema": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}, "text": map[string]any{"type": "string"}}}})
	}
	b, _ := json.Marshal(map[string]any{"model": "songbird", "stream": true, "max_tokens": 64,
		"metadata": map[string]any{"user_id": "load-" + strconv.Itoa(i%numKeys)},
		"system":   []map[string]any{{"type": "text", "text": loadSystem}}, "messages": msgs, "tools": tools})
	return b
}

func envStr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil && n > 0 {
		return n
	}
	return def
}

func envInts(k string, def []int) []int {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	var out []int
	for _, f := range strings.Split(v, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(f)); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	return out
}
