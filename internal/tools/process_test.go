package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"pigo/internal/deepseek"
)

func TestBash(t *testing.T) {
	dir := t.TempDir()
	r, _ := New(dir, time.Second, func(context.Context, deepseek.ToolCall) bool { return true })
	r.SetBusinessAllowed(true)
	t.Setenv("DEEPSEEK_API_KEY", "fake-test-key")
	for _, tc := range []struct {
		cmd       string
		code      int
		contains  string
		truncated bool
	}{
		{`printf '%s' "$PWD"; printf '%s' "${DEEPSEEK_API_KEY-unset}"`, 0, "unset", false},
		{"printf failure >&2; exit 7", 7, "failure", false},
		{"yes x | head -c 200000", 0, "x", true},
	} {
		s := execute(r, call("bash", map[string]any{"command": tc.cmd}))
		var p ProcessResult
		if json.Unmarshal([]byte(s), &p) != nil || p.ExitCode != tc.code || !strings.Contains(p.Output, tc.contains) || p.Truncated != tc.truncated || len(p.Output) > MaxOutput {
			t.Fatal(s)
		}
		if strings.Contains(p.Output, "fake-test-key") {
			t.Fatal("leaked key")
		}
		if strings.Contains(tc.cmd, "PWD") && !strings.Contains(p.Output, r.Workdir) {
			t.Fatal("wrong workdir", p.Output)
		}
	}
	r.Authorize = nil
	if s := execute(r, call("bash", map[string]any{"command": "touch denied"})); !strings.Contains(s, "permission denied") {
		t.Fatal(s)
	}
	if _, err := os.Stat(filepath.Join(dir, "denied")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
func TestProcessCancel(t *testing.T) {
	dir := t.TempDir()
	r, _ := New(dir, 500*time.Millisecond, func(context.Context, deepseek.ToolCall) bool { return true })
	r.SetBusinessAllowed(true)
	for _, cancelParent := range []bool{false, true} {
		pidfile := filepath.Join(dir, fmt.Sprintf("pid-%t", cancelParent))
		cmd := fmt.Sprintf("sleep 30 & child=$!; printf '%%s' \"$child\" > %q; wait", pidfile)
		ctx, cancel := context.WithCancel(context.Background())
		if cancelParent {
			go func() { time.Sleep(300 * time.Millisecond); cancel() }()
		}
		b, _ := json.Marshal(map[string]any{"command": cmd})
		start := time.Now()
		s := r.Execute(ctx, toolCall("bash", string(b)))
		cancel()
		var p ProcessResult
		json.Unmarshal([]byte(s), &p)
		if time.Since(start) > 2*time.Second || p.Canceled != cancelParent || p.TimedOut == cancelParent {
			t.Fatal(s)
		}
		data, err := os.ReadFile(pidfile)
		if err != nil {
			t.Fatal(err)
		}
		pid, _ := strconv.Atoi(string(data))
		// A terminated descendant may briefly be a zombie pending system reaping.
		if err = syscall.Kill(pid, 0); err == nil {
			check := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid))
			state, _ := check.Output()
			if !strings.Contains(string(state), "Z") {
				t.Fatalf("descendant %d still running: %s", pid, state)
			}
		}
	}
}
