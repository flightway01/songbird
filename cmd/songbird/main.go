// Command songbird is the single binary for every Songbird role.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/flightway01/songbird/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
