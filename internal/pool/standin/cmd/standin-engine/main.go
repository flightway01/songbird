// Command standin-engine is a stand-in for the real engine's server, for
// tests and demonstrations. It takes the same flags the agent passes to the
// real one (-m, --host, --port, --alias, --parallel, --ctx-size) and answers with canned
// tokens. STANDIN_TOKENS, STANDIN_INTERVAL and STANDIN_LOAD_DELAY shape it.
package main

import (
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/flightway01/songbird/internal/pool/standin"
)

func main() {
	model := flag.String("m", "", "model file")
	host := flag.String("host", "127.0.0.1", "listen host")
	port := flag.Int("port", 0, "listen port")
	alias := flag.String("alias", "standin", "model name")
	parallel := flag.Int("parallel", 1, "requests at once")
	ctxSize := flag.Int("ctx-size", 0, "total context; each request gets ctx-size / parallel")
	flag.Parse()
	if _, err := os.Stat(*model); err != nil {
		fmt.Fprintln(os.Stderr, "standin-engine: model file:", err)
		os.Exit(1)
	}
	o := standin.Options{Alias: *alias, Tag: os.Getenv("STANDIN_TAG")}
	if *ctxSize > 0 && *parallel > 0 {
		o.Context = *ctxSize / *parallel
	}
	if v, err := strconv.Atoi(os.Getenv("STANDIN_TOKENS")); err == nil {
		o.Tokens = v
	}
	if v, err := time.ParseDuration(os.Getenv("STANDIN_INTERVAL")); err == nil {
		o.Interval = v
	}
	if v, err := time.ParseDuration(os.Getenv("STANDIN_LOAD_DELAY")); err == nil {
		time.Sleep(v)
	}
	srv := &http.Server{Addr: net.JoinHostPort(*host, strconv.Itoa(*port)), Handler: standin.New(o), ReadHeaderTimeout: 10 * time.Second}
	fmt.Fprintln(os.Stderr, "standin-engine listening on", srv.Addr)
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, "standin-engine:", err)
		os.Exit(1)
	}
}
