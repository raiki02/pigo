package eventlog

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("invalid JSON line %q: %v", line, err)
		}
		out = append(out, obj)
	}
	return out
}

func TestOpenPermissionsAndLogFormat(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	path := filepath.Join(dir, "pigo.log")
	l, err := Open(path, 0, "sk-secret-key")
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0700 {
		t.Fatalf("dir perm: %v %v", st.Mode().Perm(), err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("file perm: %v %v", st.Mode().Perm(), err)
	}
	l.Log("info", "model.response", map[string]any{
		"component": "main", "step": 1, "finish_reason": "stop", "failed": false,
		"err": errors.New("boom"), "nested": map[string]any{"n": int64(7)},
	})
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	lines := readLines(t, path)
	if len(lines) != 1 {
		t.Fatalf("lines=%d", len(lines))
	}
	obj := lines[0]
	if obj["level"] != "info" || obj["event"] != "model.response" || obj["component"] != "main" ||
		obj["step"] != float64(1) || obj["finish_reason"] != "stop" || obj["failed"] != false || obj["err"] != "boom" {
		t.Fatal(obj)
	}
	if ts, ok := obj["time"].(string); !ok || ts == "" {
		t.Fatal("missing time", obj)
	}
	nested, _ := obj["nested"].(map[string]any)
	if nested["n"] != float64(7) {
		t.Fatal(obj)
	}
}

func TestReservedFieldNamesArePrefixed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pigo.log")
	l, err := Open(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	l.Log("warn", "evt", map[string]any{"time": "x", "level": "y", "event": "z", "a": 1})
	lines := readLines(t, path)
	if len(lines) != 1 {
		t.Fatal(lines)
	}
	obj := lines[0]
	if obj["level"] != "warn" || obj["event"] != "evt" || obj["x_time"] != "x" ||
		obj["x_level"] != "y" || obj["x_event"] != "z" || obj["a"] != float64(1) {
		t.Fatal(obj)
	}
	if obj["time"] == "x" {
		t.Fatal("reserved time was overwritten by field")
	}
}

func TestRedactsSecretsRecursively(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pigo.log")
	l, err := Open(path, 0, "sk-secret-key")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	l.Log("error", "http.error", map[string]any{
		"msg":    "Authorization: Bearer sk-secret-key failed",
		"err":    errors.New("key sk-secret-key rejected"),
		"list":   []string{"ok", "sk-secret-key"},
		"nested": map[string]any{"deep": "x sk-secret-key y"},
		"many":   []map[string]any{{"v": "sk-secret-key"}},
	})
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-secret-key") {
		t.Fatalf("secret leaked: %s", raw)
	}
	if !strings.Contains(string(raw), `[redacted]`) {
		t.Fatalf("missing redaction marker: %s", raw)
	}
}

func TestTruncateUTF8Boundary(t *testing.T) {
	if got := Truncate("abc", 10); got != "abc" {
		t.Fatal(got)
	}
	// "你好" is 6 bytes; max=4 cuts inside the second rune and backs off to 3.
	got := Truncate("你好", 4)
	if got != "你…[truncated]" {
		t.Fatalf("got %q", got)
	}
	if got := Truncate("abc", 0); got != "" {
		t.Fatal(got)
	}
	big := strings.Repeat("界", 100)
	cut := Truncate(big, 10)
	if !strings.HasPrefix(cut, "界界界") || !strings.HasSuffix(cut, "…[truncated]") || !json.Valid([]byte(`"`+cut+`"`)) {
		t.Fatal(cut)
	}
}

func TestRotationKeepsOldFile(t *testing.T) {
	payload := strings.Repeat("x", 200)
	// Measure one encoded line so the limit fits exactly two lines before rotating.
	probe := filepath.Join(t.TempDir(), "probe.log")
	pl, err := Open(probe, 0)
	if err != nil {
		t.Fatal(err)
	}
	pl.Log("info", "tick", map[string]any{"i": 0, "p": payload})
	lineSize := pl.size
	if lineSize <= 0 {
		t.Fatal("no line written")
	}
	pl.Close()

	path := filepath.Join(t.TempDir(), "pigo.log")
	l, err := Open(path, 2*lineSize+5)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		l.Log("info", "tick", map[string]any{"i": i, "p": payload})
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	old := readLines(t, path+".1")
	cur := readLines(t, path)
	if len(old) < 1 || len(cur) < 1 {
		t.Fatalf("old=%d current=%d", len(old), len(cur))
	}
	if old[0]["i"] != float64(0) {
		t.Fatal("oldest event not rotated")
	}
	total := len(old) + len(cur)
	if total != 3 {
		t.Fatalf("lost events: old=%d current=%d", len(old), len(cur))
	}
}

func TestRotationRenameFailureKeepsAppending(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "pigo.log")
	blocked := path + ".1"
	if err := os.MkdirAll(filepath.Join(blocked, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	l, err := Open(path, 200)
	if err != nil {
		t.Fatal(err)
	}
	payload := strings.Repeat("y", 120)
	for i := 0; i < 3; i++ {
		l.Log("info", "tick", map[string]any{"i": i, "p": payload})
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	lines := readLines(t, path)
	if len(lines) != 3 {
		t.Fatalf("events lost after failed rename: %d", len(lines))
	}
	if st, err := os.Stat(filepath.Join(blocked, "sub")); err != nil || !st.IsDir() {
		t.Fatal("rename target should be untouched")
	}
}

func TestNilClosedAndFailedLoggerAreNoops(t *testing.T) {
	var nilLogger *Logger
	nilLogger.Log("info", "noop", nil) // must not panic
	if err := nilLogger.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pigo.log")
	l, err := Open(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l.Log("info", "after-close", nil) // must not panic or recreate the file
	if b, err := os.ReadFile(path); err != nil || len(b) != 0 {
		t.Fatalf("closed logger wrote data: %q %v", b, err)
	}
}

func TestOpenRejectsBadPaths(t *testing.T) {
	if _, err := Open("", 0); err == nil {
		t.Fatal("empty path accepted")
	}
	dir := t.TempDir()
	if _, err := Open(dir, 0); err == nil {
		t.Fatal("directory accepted as log file")
	}
}
