package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pigo/internal/deepseek"
)

func loggingModelServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []deepseek.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) < 2 {
			t.Error("invalid model request")
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	return server
}

func runLoggingCLI(t *testing.T, server *httptest.Server, workdir string, extra ...string) (int, string, string) {
	t.Helper()
	var out, diag bytes.Buffer
	flags := append([]string{"-workdir", workdir, "-base-url", server.URL, "-thinking", "disabled", "-prompt", "hello"}, extra...)
	code := run(flags, strings.NewReader(""), &out, &diag, func(key string) string {
		if key == "DEEPSEEK_API_KEY" {
			return "sk-test-secret-key"
		}
		return ""
	}, nil)
	return code, out.String(), diag.String()
}

func readLogEvents(t *testing.T, path string) (map[string]int, []map[string]any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	var all []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("invalid JSON log line %q: %v", line, err)
		}
		ev, _ := obj["event"].(string)
		if ev == "" {
			t.Fatalf("line without event: %s", line)
		}
		seen[ev]++
		all = append(all, obj)
	}
	return seen, all
}

func TestLogFileDefaultPathAndEvents(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	server := loggingModelServer(t)
	code, _, diag := runLoggingCLI(t, server, dir)
	if code != 0 || strings.Contains(diag, "Turn stopped:") {
		t.Fatalf("exit %d: %s", code, diag)
	}
	sessions, err := filepath.Glob(filepath.Join(real, ".pigo", "sessions", "*.jsonl"))
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions: %v %v", sessions, err)
	}
	id := strings.TrimSuffix(filepath.Base(sessions[0]), ".jsonl")
	logDir := filepath.Join(real, ".pigo", "logs")
	logPath := filepath.Join(logDir, id+".log")
	if st, err := os.Stat(logDir); err != nil || st.Mode().Perm() != 0700 {
		t.Fatalf("log dir mode: %v %v", st, err)
	}
	if _, err := os.Stat(filepath.Join(logDir, "pigo.log")); !os.IsNotExist(err) {
		t.Fatalf("shared pigo.log created with per-session logs: %v", err)
	}
	if st, err := os.Stat(logPath); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("log file mode: %v %v", st, err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-test-secret-key") {
		t.Fatal("API key leaked into diagnostic log")
	}
	seen, all := readLogEvents(t, logPath)
	for _, want := range []string{"startup", "session.open", "turn.begin", "model.request", "model.response", "workflow.stop", "turn.end"} {
		if seen[want] == 0 {
			t.Fatalf("missing event %q in %v", want, seen)
		}
	}
	var startup map[string]any
	for _, obj := range all {
		if obj["event"] == "startup" {
			startup = obj
			break
		}
	}
	if startup == nil {
		t.Fatal("missing startup event")
	}
	if startup["model"] != "deepseek-flash" || startup["mode"] != "auto" ||
		startup["permission_mode"] != "default" || startup["thinking"] != "disabled" ||
		startup["component"] != "main" {
		t.Fatalf("startup fields: %+v", startup)
	}
	if startup["base_url"] != urlHostOnly(server.URL) {
		t.Fatalf("base_url: %v want %v", startup["base_url"], urlHostOnly(server.URL))
	}
	if startup["log_path"] != logPath {
		t.Fatalf("log_path: %v want %v", startup["log_path"], logPath)
	}
	if startup["session_path"] != sessions[0] {
		t.Fatalf("session_path: %v want %v", startup["session_path"], sessions[0])
	}
}

func TestLogFilePerSessionOnSwitch(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	server := loggingModelServer(t)
	var out, diag bytes.Buffer
	code := run([]string{"-workdir", dir, "-base-url", server.URL, "-thinking", "disabled"},
		strings.NewReader("hello\n/new\nagain\n/exit\n"), &out, &diag, func(key string) string {
			if key == "DEEPSEEK_API_KEY" {
				return "sk-test-secret-key"
			}
			return ""
		}, nil)
	if code != 0 || strings.Contains(diag.String(), "Turn stopped:") {
		t.Fatalf("exit %d: %s", code, diag.String())
	}
	sessions, err := filepath.Glob(filepath.Join(real, ".pigo", "sessions", "*.jsonl"))
	if err != nil || len(sessions) != 2 {
		t.Fatalf("sessions: %v %v", sessions, err)
	}
	var firstLog, secondLog string
	for _, session := range sessions {
		id := strings.TrimSuffix(filepath.Base(session), ".jsonl")
		path := filepath.Join(real, ".pigo", "logs", id+".log")
		seen, _ := readLogEvents(t, path)
		if seen["startup"] > 0 {
			if seen["session.switch"] != 0 {
				t.Fatalf("old session log received session.switch: %s %v", path, seen)
			}
			firstLog = path
			continue
		}
		if seen["session.switch"] == 0 || seen["turn.begin"] == 0 || seen["turn.end"] == 0 {
			t.Fatalf("new session log missing switch/turn events: %s %v", path, seen)
		}
		if seen["startup"] != 0 {
			t.Fatalf("new session log received startup: %s %v", path, seen)
		}
		secondLog = path
	}
	if firstLog == "" || secondLog == "" {
		t.Fatalf("expected two distinct session logs, got %q and %q", firstLog, secondLog)
	}
	seen, _ := readLogEvents(t, firstLog)
	if seen["turn.begin"] == 0 || seen["turn.end"] == 0 {
		t.Fatalf("first session log missing turn events: %v", seen)
	}
}

func TestLogFileResumeAppendsSameSessionLog(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	server := loggingModelServer(t)
	code, _, diag := runLoggingCLI(t, server, dir)
	if code != 0 || strings.Contains(diag, "Turn stopped:") {
		t.Fatalf("exit %d: %s", code, diag)
	}
	sessions, err := filepath.Glob(filepath.Join(real, ".pigo", "sessions", "*.jsonl"))
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions: %v %v", sessions, err)
	}
	id := strings.TrimSuffix(filepath.Base(sessions[0]), ".jsonl")
	logPath := filepath.Join(real, ".pigo", "logs", id+".log")
	code, _, diag = runLoggingCLI(t, server, dir, "-session", sessions[0])
	if code != 0 || strings.Contains(diag, "Turn stopped:") {
		t.Fatalf("resume exit %d: %s", code, diag)
	}
	seen, _ := readLogEvents(t, logPath)
	if seen["startup"] != 2 || seen["turn.begin"] < 2 || seen["turn.end"] < 2 {
		t.Fatalf("resumed session log not appended: %v", seen)
	}
}

func TestLogFileOffCreatesNothing(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	server := loggingModelServer(t)
	code, _, diag := runLoggingCLI(t, server, dir, "-log-file", "off")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, diag)
	}
	if _, err := os.Stat(filepath.Join(real, ".pigo", "logs")); !os.IsNotExist(err) {
		t.Fatalf("logs dir created while logging is off: %v", err)
	}
}

func TestLogFileCustomPath(t *testing.T) {
	dir := t.TempDir()
	custom := filepath.Join(t.TempDir(), "sub", "custom.log")
	server := loggingModelServer(t)
	code, _, diag := runLoggingCLI(t, server, dir, "-log-file", custom)
	if code != 0 || strings.Contains(diag, "Turn stopped:") {
		t.Fatalf("exit %d: %s", code, diag)
	}
	st, err := os.Stat(custom)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("custom log: %v %v", st, err)
	}
	seen, _ := readLogEvents(t, custom)
	if seen["startup"] == 0 || seen["turn.end"] == 0 {
		t.Fatalf("missing events in custom log: %v", seen)
	}
	raw, _ := os.ReadFile(custom)
	if !strings.Contains(string(raw), custom) {
		t.Fatalf("custom log_path not recorded: %s", raw)
	}
}

func TestLogFileOpenFailureDegrades(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(real, ".pigo"), 0700); err != nil {
		t.Fatal(err)
	}
	// A regular file where the logs directory should be blocks Open.
	if err := os.WriteFile(filepath.Join(real, ".pigo", "logs"), []byte("blocker"), 0600); err != nil {
		t.Fatal(err)
	}
	server := loggingModelServer(t)
	code, _, diag := runLoggingCLI(t, server, dir)
	if code != 0 || strings.Contains(diag, "Turn stopped:") {
		t.Fatalf("exit %d: %s", code, diag)
	}
	if !strings.Contains(diag, "Log disabled:") {
		t.Fatalf("missing degrade message: %s", diag)
	}
}
