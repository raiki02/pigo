package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pigo/internal/config"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv("PIGO_MCP_STDIO_HELPER"); mode != "" {
		os.Exit(runStdioHelper(mode))
	}
	os.Exit(m.Run())
}

type helperRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func runStdioHelper(mode string) int {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 32<<10), 2<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req helperRequest
		if json.Unmarshal([]byte(line), &req) != nil {
			continue
		}
		if len(req.ID) == 0 {
			continue // notification
		}
		if req.Method == "initialize" {
			helperWrite(map[string]any{"jsonrpc": "2.0", "method": "notifications/message", "params": map[string]any{}})
			helperWrite(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
				"protocolVersion": protocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]string{"name": "helper", "version": "1"},
			}})
			continue
		}
		if req.Method == "tools/list" {
			helperWrite(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
				"tools": []map[string]any{
					{"name": "echo", "description": "read text", "inputSchema": map[string]any{"type": "object"}},
					{"name": "fail", "description": "read failure detail", "inputSchema": map[string]any{"type": "object"}},
					{"name": "envcheck", "description": "read environment and working directory", "inputSchema": map[string]any{"type": "object"}},
				},
			}})
			continue
		}
		if req.Method != "tools/call" {
			helperWrite(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "method"}})
			continue
		}
		var call struct {
			Name      string `json:"name"`
			Arguments struct {
				Text string `json:"text"`
			} `json:"arguments"`
		}
		_ = json.Unmarshal(req.Params, &call)
		switch mode {
		case "hang":
			time.Sleep(time.Minute)
			return 0
		case "exit":
			return 1
		case "serverreq":
			helperWrite(map[string]any{"jsonrpc": "2.0", "id": 999, "method": "sampling/createMessage", "params": map[string]any{}})
			continue
		}
		helperWrite(map[string]any{"jsonrpc": "2.0", "method": "notifications/message", "params": map[string]any{}})
		switch call.Name {
		case "echo":
			helperWrite(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": "echo:" + call.Arguments.Text}},
			}})
		case "fail":
			helperWrite(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": "failure detail"}},
				"isError": true,
			}})
		case "envcheck":
			cwd, _ := os.Getwd()
			key := "unset"
			if _, ok := os.LookupEnv("DEEPSEEK_API_KEY"); ok {
				key = "set"
			}
			helperWrite(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("cwd=%s;key=%s;custom=%s", cwd, key, os.Getenv("CUSTOM_TOKEN"))}},
			}})
		default:
			helperWrite(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32602, "message": "unknown tool"}})
		}
	}
	return 0
}

func helperWrite(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = os.Stdout.Write(append(b, '\n'))
}

func stdioServer(t *testing.T, mode string) config.MCPServer {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	workdir := t.TempDir()
	real, err := filepath.EvalSymlinks(workdir)
	if err != nil {
		t.Fatal(err)
	}
	return config.MCPServer{
		ID: "local", Type: "stdio", Command: exe, Workdir: real,
		Env:     map[string]string{"PIGO_MCP_STDIO_HELPER": mode, "CUSTOM_TOKEN": "abc"},
		Timeout: 5 * time.Second,
	}
}

func TestStdioInitializeDiscoverCallClose(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "test-secret")
	server := stdioServer(t, "normal")
	c := New(server)
	ctx := context.Background()
	if err := c.Initialize(ctx); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if !c.Initialized() {
		t.Fatal("client not initialized")
	}
	defs := c.Definitions()
	if len(defs) != 3 {
		t.Fatalf("defs: %d", len(defs))
	}
	echo := ModelName("local", "echo")
	if cap, ok := c.Capability(echo); !ok || cap.Capability != CapabilityRead {
		t.Fatalf("capability: %+v %v", cap, ok)
	}
	source, origin, remote, ok := c.ToolIdentity(echo)
	if !ok || source != "local" || origin != "stdio" || remote != "echo" {
		t.Fatalf("identity: %q %q %q %v", source, origin, remote, ok)
	}
	result, err := c.Call(ctx, echo, `{"text":"hello"}`)
	if err != nil || result.IsError || result.Source != "local" || result.Text != "echo:hello" {
		t.Fatalf("echo call: %+v %v", result, err)
	}
	fail := ModelName("local", "fail")
	result, err = c.Call(ctx, fail, `{}`)
	if err == nil || !result.IsError || result.Error != "remote_tool_error" || result.Text != "failure detail" {
		t.Fatalf("fail call: %+v %v", result, err)
	}
	envcheck := ModelName("local", "envcheck")
	result, err = c.Call(ctx, envcheck, `{}`)
	if err != nil || result.IsError {
		t.Fatalf("envcheck call: %+v %v", result, err)
	}
	want := fmt.Sprintf("cwd=%s;key=unset;custom=abc", server.Workdir)
	if result.Text != want {
		t.Fatalf("envcheck text: %q want %q", result.Text, want)
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Close(closeCtx); err != nil {
		t.Fatalf("close: %v", err)
	}
	if c.Initialized() {
		t.Fatal("closed client reports initialized")
	}
	if _, err := c.Call(ctx, echo, `{}`); err == nil {
		t.Fatal("call after close succeeded")
	}
}

func TestStdioTimeoutKillsProcessAndDoesNotRetry(t *testing.T) {
	server := stdioServer(t, "hang")
	server.Timeout = 250 * time.Millisecond
	c := New(server)
	ctx := context.Background()
	if err := c.Initialize(ctx); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	name := ModelName("local", "echo")
	start := time.Now()
	result, err := c.Call(ctx, name, `{"text":"hi"}`)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || !result.IsError || result.Error != "call_failed" {
		t.Fatalf("timeout call: %+v %v", result, err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("timeout took too long: %s", elapsed)
	}
	start = time.Now()
	result, err = c.Call(ctx, name, `{"text":"hi"}`)
	if err == nil || !result.IsError || result.Error != "call_failed" {
		t.Fatalf("second call: %+v %v", result, err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("dead transport call took too long: %s", elapsed)
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Close(closeCtx); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestStdioProcessExitAndServerRequest(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"exit", "serverreq"} {
		t.Run(mode, func(t *testing.T) {
			server := stdioServer(t, mode)
			c := New(server)
			if err := c.Initialize(ctx); err != nil {
				t.Fatalf("initialize: %v", err)
			}
			result, err := c.Call(ctx, ModelName("local", "echo"), `{}`)
			if err == nil || !result.IsError || result.Error != "call_failed" {
				t.Fatalf("call: %+v %v", result, err)
			}
			closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := c.Close(closeCtx); err != nil {
				t.Fatalf("close: %v", err)
			}
		})
	}
}

func TestStdioCloseWithoutInitialize(t *testing.T) {
	c := New(stdioServer(t, "normal"))
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
}
