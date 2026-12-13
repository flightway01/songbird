// Package cli dispatches songbird subcommands.
//
// Every role (gateway, coordinator, machine agent, admin tools) ships in the
// one songbird binary as a subcommand. A role adds itself by appending an
// entry to the commands table in commands.go; the dispatcher does not change.
package cli

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
)

// Exit codes returned by Run.
const (
	ExitOK    = 0
	ExitError = 1
	ExitUsage = 2
)

// RunFunc is the body of a command. args excludes the command name.
type RunFunc func(ctx context.Context, args []string, stdout, stderr io.Writer) int

// Command is one named subcommand.
type Command struct {
	Name    string
	Summary string
	Run     RunFunc
}

// lookup finds a registered command by name.
func lookup(name string) (Command, bool) {
	for _, c := range commands() {
		if c.Name == name {
			return c, true
		}
	}
	return Command{}, false
}

// Run dispatches args (without the program name) and returns an exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stdout)
		return ExitOK
	}
	name := args[0]
	switch name {
	case "-h", "-help", "--help":
		usage(stdout)
		return ExitOK
	}
	cmd, ok := lookup(name)
	if !ok {
		fmt.Fprintf(stderr, "songbird: unknown command %q\n\n", name)
		usage(stderr)
		return ExitUsage
	}
	return cmd.Run(ctx, args[1:], stdout, stderr)
}

// usage writes the list of commands to w.
func usage(w io.Writer) {
	cmds := commands()
	sort.Slice(cmds, func(i, j int) bool { return cmds[i].Name < cmds[j].Name })
	width := 0
	for _, c := range cmds {
		width = max(width, len(c.Name))
	}
	var b strings.Builder
	b.WriteString("Usage: songbird <command> [arguments]\n\nCommands:\n")
	for _, c := range cmds {
		fmt.Fprintf(&b, "  %-*s  %s\n", width, c.Name, c.Summary)
	}
	b.WriteString("\nRun 'songbird help <command>' for details on one command.\n")
	io.WriteString(w, b.String())
}
