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
	"pigo/internal/tools"
)

func TestBashConfirmationRequiresFullPreview(t *testing.T) {
	ctx := t.Context()
	input := newInput(ctx, strings.NewReader("yes\n"))
	var log bytes.Buffer
	grants := make(fileGrants)
	registry := &tools.Registry{}
	confirm := func(command string) bool {
		args, err := json.Marshal(map[string]string{"command": command})
		if err != nil {
			t.Fatal(err)
		}
		call := deepseek.ToolCall{Function: deepseek.FunctionCall{Name: "bash", Arguments: string(args)}}
		return grants.confirm(ctx, input, &log, registry, tools.PermissionRequest{Call: call})
	}
	// The raw JSON fits, but escaping the preview makes it too long.
	if confirm(strings.Repeat("\"", 700)) || strings.Contains(log.String(), "Allow?") || !strings.Contains(log.String(), "Denied:") {
		t.Fatal(log.String())
	}
	// A rejected preview must not consume the answer for the next prompt.
	if !confirm("echo ok") || strings.Count(log.String(), "Allow?") != 1 || len(grants) != 0 {
		t.Fatal(log.String())
	}
}

// Exercise the real SSE -> workflow -> tool -> model loop with no external API.
func permissionCLI(t *testing.T, input string, args ...string) (string, string, []string) {
	t.Helper()
	dir := t.TempDir()
	results := make(chan string, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []deepseek.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) < 2 {
			t.Error("invalid model request")
			w.WriteHeader(400)
			return
		}
		n := len(req.Messages)
		w.Header().Set("Content-Type", "text/event-stream")
		if req.Messages[n-2].Role == "tool" {
			results <- req.Messages[n-2].Content
			fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}`)
		} else {
			fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"w","type":"function","function":{"name":"write","arguments":"{\"path\":\"out\",\"content\":\"ok\"}"}}]},"finish_reason":"tool_calls"}]}`)
		}
		fmt.Fprint(w, "\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	var out, diag bytes.Buffer
	flags := append([]string{"-workdir", dir, "-base-url", server.URL, "-thinking", "disabled", "-max-steps", "3"}, args...)
	code := run(flags, strings.NewReader(input), &out, &diag, func(key string) string {
		if key == "DEEPSEEK_API_KEY" {
			return "fake"
		}
		return ""
	}, nil)
	if code != 0 || strings.Contains(diag.String(), "Turn stopped:") {
		t.Fatalf("exit %d: %s", code, diag.String())
	}
	server.Close()
	close(results)
	var got []string
	for result := range results {
		got = append(got, result)
	}
	return dir, out.String() + diag.String(), got
}

func TestPermissionSessionGrantLifecycle(t *testing.T) {
	input := "first\nsession\nsecond\n/permissions\n/permissions reset\nthird\nsession\n/new\nfourth\nn\n/exit\n"
	dir, log, results := permissionCLI(t, input)
	if len(results) != 4 || strings.Count(log, "Allow?") != 3 || !strings.Contains(log, "temporary-file-grants=1") || !strings.Contains(log, "temporary-file-grants=0") {
		t.Fatal(log, results)
	}
	for _, v := range results[:3] {
		if !strings.Contains(v, `"written":2`) {
			t.Fatal(v)
		}
	}
	if !strings.Contains(results[3], `"code":"denied"`) {
		t.Fatal(results)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "out")); err != nil || string(b) != "ok" {
		t.Fatal(err)
	}
}

func TestHeadlessForcedPermission(t *testing.T) {
	for _, action := range []string{"deny", "ask"} {
		file := filepath.Join(t.TempDir(), "permissions.json")
		if err := os.WriteFile(file, []byte(`{"allow":["write"],"`+action+`":["write(out)"]}`), 0600); err != nil {
			t.Fatal(err)
		}
		dir, log, got := permissionCLI(t, "yes\n", "-prompt", "test", "-yes", "-permissions", file)
		if len(got) != 1 || !strings.Contains(got[0], `"executed":false`) || !strings.Contains(got[0], `"code":"denied"`) || strings.Contains(log, "Allow?") {
			t.Fatal(log, got)
		}
		if _, err := os.Stat(filepath.Join(dir, "out")); !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}
