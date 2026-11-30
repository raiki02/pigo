package config

import (
	"errors"
	"flag"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDeepWikiConfig(t *testing.T) {
	dir := t.TempDir()
	env := func(k string) string {
		switch k {
		case "DEEPSEEK_API_KEY":
			return "fixture"
		case "DEEPSEEK_MODEL", "DEEPSEEK_BASE_URL":
			return ""
		default:
			t.Fatalf("unexpected environment lookup: %s", k)
			return ""
		}
	}
	parse := func(flags ...string) (Config, error) {
		return Parse(append([]string{"-workdir", dir}, flags...), env)
	}
	c, err := parse()
	if err != nil || c.DeepWiki || c.DeepWikiTimeout != 60*time.Second {
		t.Fatal("defaults", c.DeepWiki, c.DeepWikiTimeout, err)
	}
	for _, timeout := range []string{"1ns", "60s", "300s"} {
		c, err := parse("-deepwiki", "-deepwiki-timeout", timeout)
		want, _ := time.ParseDuration(timeout)
		if err != nil || !c.DeepWiki || c.DeepWikiTimeout != want {
			t.Fatal(timeout, err)
		}
	}
	for _, enabled := range []string{"true", "false"} {
		for _, timeout := range []string{"0", "-1ns", "300.000000001s", "1h", "bad"} {
			if _, err := parse("-deepwiki="+enabled, "-deepwiki-timeout", timeout); err == nil {
				t.Fatal("accepted invalid timeout", enabled, timeout)
			}
		}
	}
	for _, flags := range [][]string{{"-deepwiki=bad"}, {"-deepwiki-timeout"}, {"-deepwiki-endpoint", "https://example.com"}, {"-deepwiki-api-key", "fixture"}} {
		if _, err := parse(flags...); err == nil {
			t.Fatal("accepted flags", flags)
		}
	}
	c, err = parse("-deepwiki=false")
	if err != nil || c.DeepWiki {
		t.Fatal("explicit disable", err)
	}
}

func TestParse(t *testing.T) {
	dir := t.TempDir()
	env := func(k string) string {
		return map[string]string{"DEEPSEEK_API_KEY": "test-secret", "DEEPSEEK_MODEL": "env-model", "DEEPSEEK_BASE_URL": "http://127.0.0.1:1234"}[k]
	}
	c, err := Parse([]string{"-workdir", dir, "-model", "flag-model"}, env)
	if err != nil || c.Model != "flag-model" || c.Mode != "auto" || c.Yes || c.MaxSteps != 20 || c.RequestTimeout != 120*time.Second {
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

func TestModeConfig(t *testing.T) {
	dir := t.TempDir()
	env := func(k string) string {
		switch k {
		case "DEEPSEEK_API_KEY":
			return "fake"
		case "DEEPSEEK_MODEL", "DEEPSEEK_BASE_URL":
			return ""
		default:
			t.Fatalf("unexpected environment lookup: %s", k)
			return ""
		}
	}
	parse := func(extra ...string) (Config, error) {
		return Parse(append([]string{"-workdir", dir}, extra...), env)
	}
	for _, mode := range []string{"auto", "plan", "execute"} {
		for _, yes := range []bool{false, true} {
			c, err := parse("-mode", mode, "-yes="+strconv.FormatBool(yes))
			if err != nil || c.Mode != mode || c.Yes != yes || !c.AutoCompact || c.CompactTrigger != 786432 || c.CompactTarget != 524288 {
				t.Fatalf("mode %s, yes %t: %+v, %v", mode, yes, c, err)
			}
		}
	}
	for _, mode := range []string{"", "unknown", "AUTO", "Plan", "EXECUTE", " auto", "plan ", "auto|plan|execute"} {
		if _, err := parse("-mode=" + mode); err == nil || !strings.Contains(err.Error(), "mode must be auto, plan, or execute") {
			t.Fatalf("invalid mode %q: %v", mode, err)
		}
	}
	if _, err := parse("-mode"); err == nil {
		t.Fatal("accepted missing mode argument")
	}
	c, err := parse("-h")
	if !errors.Is(err, flag.ErrHelp) || c.Mode != "auto" || c.Yes {
		t.Fatalf("help: %+v, %v", c, err)
	}
}

func TestCompactionConfig(t *testing.T) {
	dir := t.TempDir()
	var lookups []string
	env := func(k string) string {
		lookups = append(lookups, k)
		if k == "DEEPSEEK_API_KEY" {
			return "fake"
		}
		return ""
	}
	parse := func(extra ...string) (Config, error) {
		return Parse(append([]string{"-workdir", dir}, extra...), env)
	}
	c, err := parse()
	if err != nil || !c.AutoCompact || c.CompactTrigger != 786432 || c.CompactTarget != 524288 {
		t.Fatalf("defaults: %+v, %v", c, err)
	}
	for _, k := range lookups {
		if k != "DEEPSEEK_MODEL" && k != "DEEPSEEK_BASE_URL" && k != "DEEPSEEK_API_KEY" {
			t.Fatalf("new environment lookup: %s", k)
		}
	}
	for _, limits := range [][2]int{{1, 2}, {1048574, 1048575}, {524288, 786432}} {
		c, err := parse("-auto-compact=false", "-compact-target", strconv.Itoa(limits[0]), "-compact-trigger", strconv.Itoa(limits[1]))
		if err != nil || c.AutoCompact || c.CompactTarget != limits[0] || c.CompactTrigger != limits[1] {
			t.Fatalf("limits %v: %+v, %v", limits, c, err)
		}
	}
	for _, limits := range [][2]int{{0, 2}, {-1, 2}, {1, 0}, {1, -1}, {1, 1}, {2, 1}, {1, 1048576}, {1, 1048577}} {
		for _, auto := range []string{"true", "false"} {
			_, err := parse("-auto-compact="+auto, "-compact-target", strconv.Itoa(limits[0]), "-compact-trigger", strconv.Itoa(limits[1]))
			if err == nil || !strings.Contains(err.Error(), "0 < target < trigger < 1048576") {
				t.Fatalf("accepted limits %v (auto %s): %v", limits, auto, err)
			}
		}
	}
	for _, flags := range [][]string{{"-compact"}, {"-compact-target", "1KiB"}, {"-compact-trigger", "1.5"}, {"-auto-compact=invalid"}} {
		if _, err := parse(flags...); err == nil {
			t.Fatalf("accepted flags %v", flags)
		}
	}
}
