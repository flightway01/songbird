// Package version reports build information for the songbird binary.
//
// Version, Commit and Date are set at link time, for example:
//
//	go build -ldflags "-X github.com/flightway01/songbird/internal/version.Version=v0.1.0" ./cmd/songbird
package version

import (
	"encoding/json"
	"fmt"
	"io"
	"runtime"
)

// Stamped at build time with -ldflags -X. Defaults apply to plain `go build`.
var (
	Version = "dev"
	Commit  = "unknown"
	Date    = "unknown"
)

// Info is the build information printed by `songbird version`.
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	Date      string `json:"date"`
	GoVersion string `json:"go_version"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
}

// Get returns the build information of the running binary.
func Get() Info {
	return Info{
		Version:   Version,
		Commit:    Commit,
		Date:      Date,
		GoVersion: runtime.Version(),
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
	}
}

// String renders the info as one human-readable line.
func (i Info) String() string {
	return fmt.Sprintf("songbird %s (commit %s, built %s, %s %s/%s)",
		i.Version, i.Commit, i.Date, i.GoVersion, i.OS, i.Arch)
}

// Write prints the info to w, as indented JSON when asJSON is true.
func (i Info) Write(w io.Writer, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(i)
	}
	_, err := fmt.Fprintln(w, i.String())
	return err
}
