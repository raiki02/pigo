package config

import (
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	dir := t.TempDir()
	env := func(k string) string {
		return map[string]string{"DEEPSEEK_API_KEY": "test-secret", "DEEPSEEK_MODEL": "env-model", "DEEPSEEK_BASE_URL": "http://127.0.0.1:1234"}[k]
	}
	c, err := Parse([]string{"-workdir", dir, "-model", "flag-model"}, env)
	if err != nil || c.Model != "flag-model" || c.MaxSteps != 20 || c.RequestTimeout != 120*time.Second {
		t.Fatalf("%+v %v", c, err)
	}
	for _, extra := range [][]string{{"-max-steps", "0"}, {"-bash-timeout", "301s"}, {"-base-url", "http://example.com"}, {"-workdir", "/nonexistent"}} {
		if _, err := Parse(append([]string{"-workdir", dir}, extra...), env); err == nil {
			t.Fatal(extra)
		}
	}
	_, err = Parse([]string{"-workdir", dir}, func(string) string { return "" })
	if err == nil || strings.Contains(err.Error(), "test-secret") {
		t.Fatal(err)
	}
}
