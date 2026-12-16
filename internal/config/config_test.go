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
	if err != nil || c.LogFile != "" || c.LogDir != filepath.Join(real, ".pigo", "logs") {
		t.Fatalf("default log: file %q dir %q %v", c.LogFile, c.LogDir, err)
	}
	sessionPath := filepath.Join(real, ".pigo", "sessions", "20261216T112638-2157428704.jsonl")
	want := filepath.Join(real, ".pigo", "logs", "20261216T112638-2157428704.log")
	if got := c.LogPath(sessionPath); got != want {
		t.Fatalf("LogPath: %q want %q", got, want)
	}
	if got := c.LogPath(""); got != "" {
		t.Fatalf("LogPath empty session: %q", got)
	}
}

func TestLogFileFlagOffAndCustom(t *testing.T) {
	dir := t.TempDir()
	c, err := logFileParse(t, dir, "-log-file", "off")
	if err != nil || c.LogFile != "" || c.LogDir != "" {
		t.Fatalf("off: file %q dir %q %v", c.LogFile, c.LogDir, err)
	}
	if got := c.LogPath(filepath.Join(dir, ".pigo", "sessions", "x.jsonl")); got != "" {
		t.Fatalf("off LogPath: %q", got)
	}
	custom := filepath.Join(t.TempDir(), "custom.log")
	c, err = logFileParse(t, dir, "-log-file", custom)
	if err != nil || c.LogFile != custom || c.LogDir != "" {
		t.Fatalf("custom: file %q dir %q %v", c.LogFile, c.LogDir, err)
	}
	if got := c.LogPath(filepath.Join(dir, ".pigo", "sessions", "x.jsonl")); got != custom {
		t.Fatalf("custom LogPath: %q want %q", got, custom)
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
