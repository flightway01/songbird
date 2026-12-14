package cli

import (
	"flag"
	"fmt"
	"io"
	"strings"
)

// isHelp reports whether a is a request for help.
func isHelp(a string) bool {
	switch a {
	case "-h", "-help", "--help", "help":
		return true
	}
	return false
}

// subHelp prints usage and the subcommand's flags to stdout when args ask
// for help, so `songbird audit verify --help` exits 0 like `--help` on the
// group does.
func subHelp(fs *flag.FlagSet, usage string, args []string, stdout io.Writer) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-h" || a == "-help" || a == "--help" {
			fmt.Fprintln(stdout, usage)
			fmt.Fprintf(stdout, "\nflags for %s:\n", fs.Name())
			fs.SetOutput(stdout)
			fs.PrintDefaults()
			return true
		}
	}
	return false
}

// listFlag is a flag that may be given more than once.
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }
