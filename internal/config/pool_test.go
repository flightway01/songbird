package config

import (
	"strings"
	"testing"
)

func TestPoolModelContext(t *testing.T) {
	cfg, err := Load(writeFile(t, minimal+`
pool:
  enabled: true
  models:
    - {name: m1}
    - {name: m2, context: 32768}
`), noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Pool.Policy("m1").Context; got != DefaultPoolContext {
		t.Errorf("default context = %d", got)
	}
	if got := cfg.Pool.Policy("m2").Context; got != 32768 {
		t.Errorf("context = %d", got)
	}
	if got := cfg.Pool.Policy("unlisted").Context; got != DefaultPoolContext {
		t.Errorf("unlisted model's context = %d", got)
	}
	for _, bad := range []string{"100", "2000000", "-1"} {
		_, err := Load(writeFile(t, minimal+"pool:\n  enabled: true\n  models: [{name: m1, context: "+bad+"}]\n"), noEnv)
		if err == nil || !strings.Contains(err.Error(), "pool.models[0].context") {
			t.Errorf("context %s: %v", bad, err)
		}
	}
}
