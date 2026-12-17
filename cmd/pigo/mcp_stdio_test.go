package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pigo/internal/config"
	"pigo/internal/deepseek"
	"pigo/internal/mcp"
)

type fakeMCPLifecycle struct {
	initialized bool
	closed      bool
}

func (f *fakeMCPLifecycle) Initialized() bool { return f.initialized }
func (f *fakeMCPLifecycle) Definitions() []deepseek.ToolDefinition {
	return nil
}
func (f *fakeMCPLifecycle) Validate(string, string) error { return nil }
func (f *fakeMCPLifecycle) Call(context.Context, string, string) (mcp.Result, error) {
	return mcp.Result{IsError: true, Error: "call_failed"}, nil
}
func (f *fakeMCPLifecycle) ToolIdentity(string) (string, string, string, bool) {
	return "local", "stdio", "", false
}
func (f *fakeMCPLifecycle) Initialize(context.Context) error {
	f.initialized = true
	return nil
}
func (f *fakeMCPLifecycle) Close(context.Context) error {
	f.closed = true
	return nil
}

func TestStdioMCPStartupRequiresExplicitAllowFlag(t *testing.T) {
	cases := []struct {
		name      string
		mode      string
		allow     bool
		yes       bool
		wantCalls int
	}{
		{"auto_skipped", "auto", false, false, 0},
		{"plan_skipped", "plan", false, false, 0},
		{"auto_yes_still_skipped", "auto", false, true, 0},
		{"auto_allowed", "auto", true, false, 1},
		{"plan_allowed", "plan", true, false, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			text := `{"mcpServers":{"local":{"type":"stdio","command":"/bin/true"}}}`
			if err := os.WriteFile(filepath.Join(dir, "mcp.json"), []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			model := loggingModelServer(t)
			args := []string{"-workdir", dir, "-base-url", model.URL, "-thinking", "disabled",
				"-prompt", "hello", "-mode", tc.mode}
			if tc.allow {
				args = append(args, "-allow-mcp-stdio")
			}
			if tc.yes {
				args = append(args, "-yes")
			}
			calls := 0
			var lifecycles []*fakeMCPLifecycle
			var out, diag bytes.Buffer
			code := runWithMCPFactory(args, strings.NewReader(""), &out, &diag, func(key string) string {
				if key == "DEEPSEEK_API_KEY" {
					return "sk-test-secret-key"
				}
				return ""
			}, nil, func(server config.MCPServer) MCPLifecycle {
				calls++
				lc := &fakeMCPLifecycle{}
				lifecycles = append(lifecycles, lc)
				return lc
			})
			if code != 0 {
				t.Fatalf("exit code %d, diag: %s", code, diag.String())
			}
			if calls != tc.wantCalls {
				t.Fatalf("factory calls = %d, want %d; diag: %s", calls, tc.wantCalls, diag.String())
			}
			if tc.wantCalls == 0 {
				if !strings.Contains(diag.String(), "skipped configured stdio service") ||
					!strings.Contains(diag.String(), "-allow-mcp-stdio") {
					t.Fatalf("missing skip notice: %s", diag.String())
				}
			} else {
				if !strings.Contains(diag.String(), "explicitly enabled by -allow-mcp-stdio") {
					t.Fatalf("missing allow notice: %s", diag.String())
				}
				if len(lifecycles) != 1 || !lifecycles[0].initialized || !lifecycles[0].closed {
					t.Fatalf("lifecycle not initialized/closed: %+v", lifecycles)
				}
			}
		})
	}
}
