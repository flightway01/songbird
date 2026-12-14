package cli

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/flightway01/songbird/internal/evals/evalcli"
	"github.com/flightway01/songbird/internal/version"
)

// commands is the single registration table. Later phases add agent and
// others here. It is a function rather than a variable so that the help
// command can refer back to the table without an initialisation cycle.
func commands() []Command {
	return []Command{
		{Name: "agent", Summary: "Run a pooled machine: agent join|run", Run: runAgent},
		{Name: "audit", Summary: "Check or list the audit log of admin actions: audit verify|list", Run: runAudit},
		{Name: "config", Summary: "Validate a config file: config check [--config FILE]", Run: runConfig},
		{Name: "eval", Summary: "Evals on your own code: eval build|run|scores|table|selfcheck|compare --config FILE", Run: evalcli.Run},
		{Name: "help", Summary: "Show usage, or details for one command", Run: runHelp},
		{Name: "keys", Summary: "Manage API keys: keys create|list|revoke", Run: runKeys},
		{Name: "machines", Summary: "Manage pooled machines: machines invite|list|approve|revoke", Run: runMachines},
		{Name: "models", Summary: "Register model files for the pool: models add|list", Run: runModels},
		{Name: "report", Summary: "Usage, speed and cost from the route record: report [--config FILE] [--file FILE]", Run: runReport},
		{Name: "serve", Summary: "Run the gateway: serve [--config FILE]", Run: runServe},
		{Name: "version", Summary: "Print version and build information", Run: runVersion},
	}
}

func runHelp(_ context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stdout)
		return ExitOK
	}
	cmd, ok := lookup(args[0])
	if !ok {
		fmt.Fprintf(stderr, "songbird: unknown command %q\n\n", args[0])
		usage(stderr)
		return ExitUsage
	}
	fmt.Fprintf(stdout, "songbird %s: %s\n", cmd.Name, cmd.Summary)
	return ExitOK
}

func runVersion(_ context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print as JSON")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "songbird version: unexpected argument %q\n", fs.Arg(0))
		return ExitUsage
	}
	if err := version.Get().Write(stdout, *asJSON); err != nil {
		fmt.Fprintf(stderr, "songbird version: %v\n", err)
		return ExitError
	}
	return ExitOK
}
