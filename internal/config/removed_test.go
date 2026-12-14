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
		for _, want := range []string{tc.path + " (line ", "machine pool was removed", "where: own", "model server on your own hardware", "where: hosted"} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s: %q does not say %q", name, msg, want)
			}
		}
	}
}

// where: rented was renamed to hosted; the old value is refused and the
// message says what to use. hosted keeps rented's defaults.
func TestRentedWasRenamed(t *testing.T) {
	t.Parallel()
	got := errorsOf(t, strings.Replace(minimal, "where: own", "where: rented", 1))
	wantAll(t, got, "backends[0].where: rented was renamed: use hosted")
	cfg, err := Load(writeFile(t, strings.Replace(minimal, "where: own", "where: hosted", 1)), noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := cfg.Backend("local"); b.ImageURLs != ImageURLsRefuse || b.ReasoningEffort != EffortSend {
		t.Errorf("hosted defaults: image_urls %q, reasoning_effort %q", b.ImageURLs, b.ReasoningEffort)
	}
}
