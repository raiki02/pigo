package config

import (
	"os"
	"path/filepath"
	"testing"
)

func logFileParse(t *testing.T, dir string, args ...string) (Config, error) {
	t.Helper()
	return Parse(append([]string{"-workdir", dir}, args...), func(k string) string {
		if k == "DEEPSEEK_API_KEY" {
			return "fake"
		}
		return ""
	})
}

func TestLogFileFlagDefault(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := logFileParse(t, dir)
	if err != nil || c.LogFile != filepath.Join(real, ".pigo", "logs", "pigo.log") {
		t.Fatalf("default log file: %q %v", c.LogFile, err)
	}
}

func TestLogFileFlagOffAndCustom(t *testing.T) {
	dir := t.TempDir()
	c, err := logFileParse(t, dir, "-log-file", "off")
	if err != nil || c.LogFile != "" {
		t.Fatalf("off: %q %v", c.LogFile, err)
	}
	custom := filepath.Join(t.TempDir(), "custom.log")
	c, err = logFileParse(t, dir, "-log-file", custom)
	if err != nil || c.LogFile != custom {
		t.Fatalf("custom: %q %v", c.LogFile, err)
	}
}

func TestLogFileFlagRelativeUsesStartupCWD(t *testing.T) {
	t.Chdir(t.TempDir())
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	c, err := logFileParse(t, t.TempDir(), "-log-file", "logs/rel.log")
	if err != nil || c.LogFile != filepath.Join(cwd, "logs", "rel.log") {
		t.Fatalf("relative: %q %v", c.LogFile, err)
	}
}
