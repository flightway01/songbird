package config

import (
	"errors"
	"strings"
	"testing"
)

// A config written for the version with the machine pool fails with a
// message that says what to use instead, for the top-level section and for
// a backend of that kind.
func TestRemovedPoolSettingsFailClearly(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ body, path string }{
		"section": {minimal + "pool:\n  enabled: false\n", "pool"},
		"backend kind": {`
backends:
  - id: pooled
    kind: pool
    where: own
    models: ["m1"]
routing:
  rules:
    - name: default
      match: {model: songbird}
      targets: [{backend: pooled, model: m1}]
`, "backends[0].kind"},
	} {
		_, err := Load(writeFile(t, tc.body), noEnv)
		var errs Errors
		if !errors.As(err, &errs) || len(errs) != 1 {
			t.Fatalf("%s: want one error, got %v", name, err)
		}
		msg := errs[0].Error()
		for _, want := range []string{tc.path + " (line ", "machine pool was removed", "where: own", "model server on your own hardware", "where: rented"} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s: %q does not say %q", name, msg, want)
			}
		}
	}
}
