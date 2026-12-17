package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
		case "malformed":
			helperWriteRaw([]byte("this is not json"))
			continue
		case "wrongid":
			helperWrite(map[string]any{"jsonrpc": "2.0", "id": 999999, "result": map[string]any{}})
			continue
		case "bigline":
			helperWriteRaw([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"content":[{"type":"text","text":"` + strings.Repeat("x", maxStdioMessage) + `"}]}}`))
			continue
		case "bigqueue":
			for i := 0; i < 5; i++ {
				helperWrite(map[string]any{"jsonrpc": "2.0", "id": 1000 + i, "result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": strings.Repeat("x", 1_000_000)}},
				}})
			}
			continue
		}
		if raw := os.Getenv("PIGO_MCP_STDIO_HELPER_NOTIFY"); raw != "" {
			n, _ := strconv.Atoi(raw)
			for i := 0; i < n; i++ {
				helperWrite(map[string]any{"jsonrpc": "2.0", "method": "notifications/message", "params": map[string]any{}})
			}
		} else {
			helperWrite(map[string]any{"jsonrpc": "2.0", "method": "notifications/message", "params": map[string]any{}})
		}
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
			secret := "unset"
			if _, ok := os.LookupEnv("PIGO_MCP_TEST_SECRET"); ok {
				secret = "set"
			}
			path := "unset"
			if _, ok := os.LookupEnv("PATH"); ok {
				path = "set"
			}
			helperWrite(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("cwd=%s;key=%s;custom=%s;secret=%s;path=%s", cwd, key, os.Getenv("CUSTOM_TOKEN"), secret, path)}},
			}})
		default:
			helperWrite(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32602, "message": "unknown tool"}})
		}
	}
	if mode == "ignoreclose" {
		time.Sleep(5 * time.Second)
	}
	return 0
}

func helperWriteRaw(b []byte) {
	_, _ = os.Stdout.Write(append(b, '\n'))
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
	t.Setenv("PIGO_MCP_TEST_SECRET", "must-not-leak")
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
	want := fmt.Sprintf("cwd=%s;key=unset;custom=abc;secret=unset;path=set", server.Workdir)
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

func TestStdioEnvAllowlistCwdAndExplicitKey(t *testing.T) {
	t.Setenv("PIGO_MCP_TEST_SECRET", "host-secret")
	t.Setenv("DEEPSEEK_API_KEY", "host-key")
	server := stdioServer(t, "normal")
	sub := filepath.Join(server.Workdir, "sub")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	realSub, err := filepath.EvalSymlinks(sub)
	if err != nil {
		t.Fatal(err)
	}
	server.Cwd = realSub
	c := New(server)
	ctx := context.Background()
	if err := c.Initialize(ctx); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	result, err := c.Call(ctx, ModelName("local", "envcheck"), `{}`)
	if err != nil || result.IsError {
		t.Fatalf("envcheck: %+v %v", result, err)
	}
	want := fmt.Sprintf("cwd=%s;key=unset;custom=abc;secret=unset;path=set", realSub)
	if result.Text != want {
		t.Fatalf("envcheck text: %q want %q", result.Text, want)
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Close(closeCtx); err != nil {
		t.Fatalf("close: %v", err)
	}

	explicit := stdioServer(t, "normal")
	explicit.Env["DEEPSEEK_API_KEY"] = "configured"
	c = New(explicit)
	if err := c.Initialize(ctx); err != nil {
		t.Fatalf("initialize explicit: %v", err)
	}
	result, err = c.Call(ctx, ModelName("local", "envcheck"), `{}`)
	if err != nil || result.IsError || !strings.Contains(result.Text, ";key=set;") {
		t.Fatalf("explicit envcheck: %+v %v", result, err)
	}
	closeCtx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	if err := c.Close(closeCtx2); err != nil {
		t.Fatalf("close explicit: %v", err)
	}
}

func TestStdioNotificationFloodBounded(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		count   string
		wantErr bool
	}{
		{"allowed_60", "60", false},
		{"over_64", "65", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := stdioServer(t, "normal")
			server.Env["PIGO_MCP_STDIO_HELPER_NOTIFY"] = tc.count
			c := New(server)
			if err := c.Initialize(ctx); err != nil {
				t.Fatalf("initialize: %v", err)
			}
			name := ModelName("local", "echo")
			result, err := c.Call(ctx, name, `{"text":"hi"}`)
			if tc.wantErr {
				if err == nil || !result.IsError || result.Error != "call_failed" {
					t.Fatalf("call: %+v %v", result, err)
				}
				start := time.Now()
				if _, err := c.Call(ctx, name, `{}`); err == nil {
					t.Fatal("second call succeeded after protocol error")
				}
				if elapsed := time.Since(start); elapsed > time.Second {
					t.Fatalf("dead call took too long: %s", elapsed)
				}
			} else if err != nil || result.IsError || result.Text != "echo:hi" {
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

func TestStdioOversizeAndMalformedFailFast(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"malformed", "wrongid", "bigline", "bigqueue"} {
		t.Run(mode, func(t *testing.T) {
			c := New(stdioServer(t, mode))
			if err := c.Initialize(ctx); err != nil {
				t.Fatalf("initialize: %v", err)
			}
			name := ModelName("local", "echo")
			result, err := c.Call(ctx, name, `{}`)
			if err == nil || !result.IsError || result.Error != "call_failed" {
				t.Fatalf("call: %+v %v", result, err)
			}
			start := time.Now()
			if _, err := c.Call(ctx, name, `{}`); err == nil {
				t.Fatal("second call succeeded after protocol error")
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("dead call took too long: %s", elapsed)
			}
			closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := c.Close(closeCtx); err != nil {
				t.Fatalf("close: %v", err)
			}
		})
	}
}

func TestStdioCloseHardTimeout(t *testing.T) {
	ctx := context.Background()
	c := New(stdioServer(t, "ignoreclose"))
	if err := c.Initialize(ctx); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := c.Close(closeCtx)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("close error: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("close took too long: %s", elapsed)
	}
}

func TestStdioWorkdirAndCwdRequired(t *testing.T) {
	ctx := context.Background()
	for _, mut := range []func(*config.MCPServer){
		func(s *config.MCPServer) { s.Workdir = "" },
		func(s *config.MCPServer) { s.Workdir = "relative" },
		func(s *config.MCPServer) { s.Cwd = "relative" },
	} {
		server := stdioServer(t, "normal")
		mut(&server)
		c := New(server)
		if err := c.Initialize(ctx); err == nil {
			t.Fatal("initialize succeeded with invalid workdir/cwd")
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("close: %v", err)
		}
	}
}

func TestStdioConcurrentCallAndClose(t *testing.T) {
	ctx := context.Background()
	c := New(stdioServer(t, "normal"))
	if err := c.Initialize(ctx); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.Call(ctx, ModelName("local", "echo"), `{"text":"hi"}`)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(20 * time.Millisecond)
		closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = c.Close(closeCtx)
	}()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("concurrent call/close deadlocked")
	}
}
