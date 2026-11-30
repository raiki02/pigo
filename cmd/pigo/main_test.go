package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode"

	"pigo/internal/agent"
	"pigo/internal/config"
	"pigo/internal/deepseek"
	"pigo/internal/mcp"
	"pigo/internal/session"
	"pigo/internal/tools"
)

type cliFakeRemote struct {
	ready              bool
	initializes, calls int
	closes             int
	defs               []deepseek.ToolDefinition
	init               func(context.Context) error
	close              func(context.Context) error
	call               func(context.Context, string, string) (mcp.Result, error)
}

func (f *cliFakeRemote) Initialized() bool { return f.ready }
func (f *cliFakeRemote) Definitions() []deepseek.ToolDefinition {
	if f.defs != nil {
		return f.defs
	}
	var defs []deepseek.ToolDefinition
	for _, remote := range []string{"lookup", "contents", "question"} {
		defs = append(defs, deepseek.ToolDefinition{Type: "function", Function: deepseek.FunctionDefinition{
			Name: mcp.ModelName("fixture", remote), Parameters: json.RawMessage(`{"type":"object","properties":{"repoName":{"type":"string"},"question":{"type":"string"}},"additionalProperties":false}`),
		}})
	}
	return defs
}
func (f *cliFakeRemote) ToolIdentity(name string) (string, string, string, bool) {
	for _, remote := range []string{"lookup", "contents", "question"} {
		if name == mcp.ModelName("fixture", remote) {
			return "fixture", "https://fixture.example", remote, true
		}
	}
	return "", "", "", false
}
func (f *cliFakeRemote) Validate(name, raw string) error {
	var fields map[string]json.RawMessage
	if !f.ready || len(raw) > 32<<10 || json.Unmarshal([]byte(raw), &fields) != nil || fields["repoName"] == nil {
		return errors.New("PRIVATE invalid arguments")
	}
	for _, def := range f.Definitions() {
		if name == def.Function.Name {
			return nil
		}
	}
	return errors.New("PRIVATE unknown tool")
}
func (f *cliFakeRemote) Initialize(ctx context.Context) error {
	f.initializes++
	if f.init != nil {
		if err := f.init(ctx); err != nil {
			return err
		}
	}
	f.ready = true
	return nil
}
func (f *cliFakeRemote) Call(ctx context.Context, name, raw string) (mcp.Result, error) {
	f.calls++
	if f.call != nil {
		return f.call(ctx, name, raw)
	}
	return mcp.Result{Text: "fixture remote data"}, nil
}
func (f *cliFakeRemote) Close(ctx context.Context) error {
	f.closes++
	f.ready = false
	if f.close != nil {
		return f.close(ctx)
	}
	return nil
}

func writeCLIConfig(t *testing.T, dir, timeout string) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"fixture": map[string]any{"type": "http", "url": "https://fixture.example/mcp", "timeout": timeout}}})
	if err := os.WriteFile(filepath.Join(dir, "mcp.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCLIMCPLifecycle(t *testing.T) {
	for _, mode := range []string{"disabled", "enabled", "init_failure", "invalid_metadata", "timeout", "interrupt", "sigterm", "cleanup_failure", "close_bound"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "fixture.jsonl")
			var modelCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				modelCalls.Add(1)
				t.Error("startup/exit must not request model")
				stop(w)
			}))
			defer srv.Close()
			signals := make(chan os.Signal, 1)
			constructed := 0
			fake := &cliFakeRemote{}
			var initContext context.Context
			fake.init = func(ctx context.Context) error {
				initContext = ctx
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > time.Second {
					t.Error("initialization missing independent timeout")
				}
				switch mode {
				case "init_failure":
					return errors.New("PRIVATE session/header/remote error \x1b[2J")
				case "timeout", "interrupt", "sigterm":
					if mode == "interrupt" {
						signals <- os.Interrupt
					} else if mode == "sigterm" {
						signals <- syscall.SIGTERM
					}
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			}
			fake.close = func(ctx context.Context) error {
				if ctx.Err() != nil {
					t.Error("cleanup inherited canceled root")
				}
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > 3*time.Second {
					t.Error("cleanup not bounded to 3s")
				}
				if initContext != nil && initContext.Err() == nil {
					t.Error("initialization context leaked")
				}
				if mode == "cleanup_failure" {
					return errors.New("PRIVATE session/header/remote cleanup error")
				}
				if mode == "close_bound" {
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			}
			if mode == "invalid_metadata" {
				fake.defs = []deepseek.ToolDefinition{{Type: "function"}}
			}
			args := []string{"-workdir", dir, "-session", path}
			if mode != "disabled" {
				writeCLIConfig(t, dir, "25ms")
			}
			var out, errout bytes.Buffer
			start := time.Now()
			code := runWithMCPFactory(args, strings.NewReader("/exit\n"), &out, &errout, envFor(srv.URL), signals, func(server config.MCPServer) MCPLifecycle {
				constructed++
				if server.Timeout != 25*time.Millisecond {
					t.Error("constructor timeout", server.Timeout)
				}
				return fake
			})
			wantCode, wantConstructed := 0, 1
			if mode == "disabled" {
				wantConstructed = 0
			}
			switch mode {
			case "init_failure", "invalid_metadata", "timeout", "interrupt", "sigterm":
				wantCode = 1
			}
			if code != wantCode || constructed != wantConstructed || fake.initializes != wantConstructed || fake.closes != wantConstructed || fake.calls != 0 || modelCalls.Load() != 0 {
				t.Fatal(code, constructed, fake, errout.String())
			}
			if mode == "close_bound" && (time.Since(start) < 3*time.Second || time.Since(start) > 5*time.Second) {
				t.Fatal("unbounded close", time.Since(start))
			}
			display := out.String() + errout.String()
			if strings.Contains(display, "PRIVATE") || strings.ContainsRune(display, '\x1b') {
				t.Fatal("remote error leaked", display)
			}
			category := map[string]string{"init_failure": "initialization_failed", "invalid_metadata": "invalid_metadata", "timeout": "timeout", "interrupt": "canceled", "sigterm": "canceled", "cleanup_failure": "cleanup_failed", "close_bound": "timeout"}[mode]
			if category != "" && !strings.Contains(display, category) {
				t.Fatal("missing fixed classification", display)
			}
			store := openCLISession(t, dir, path)
			if len(store.Pending()) != 0 {
				t.Fatal("startup produced pending tools")
			}
		})
	}
}

func TestCLIMCPAuthorizationAndPlan(t *testing.T) {
	for _, tc := range []struct {
		name, mode, input string
		single, yes       bool
		wantCalls         int
	}{
		{"single denied", "auto", "", true, false, 0},
		{"single yes", "auto", "", true, true, 1},
		{"interactive denied", "auto", "task\nn\n/exit\n", false, false, 0},
		{"interactive allowed", "auto", "task\ny\n/exit\n", false, false, 1},
		{"execute authorization", "execute", "task\ny\n/exit\n", false, false, 1},
		{"plan locked yes", "plan", "", true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			question := "question\n\u202econcealed"
			raw, _ := json.Marshal(map[string]any{"repoName": []string{"owner/repo", "other/repo"}, "question": question})
			fake := &cliFakeRemote{}
			writeCLIConfig(t, dir, "60s")
			fake.call = func(_ context.Context, name, args string) (mcp.Result, error) {
				if name != mcp.ModelName("fixture", "question") || args != string(raw) {
					t.Error("authorization changed outgoing data", name, args)
				}
				return mcp.Result{IsError: true, Error: "remote_tool_error", Text: "PRIVATE_REMOTE_RESULT \x1b[2J"}, errors.New("PRIVATE_REMOTE_ERROR")
			}
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req deepseek.Request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				found := false
				for _, def := range req.Tools {
					found = found || def.Function.Name == mcp.ModelName("fixture", "question")
				}
				if found != (tc.mode != "plan") {
					t.Error("mode tools violated", tc.mode, req.Tools)
				}
				if requests.Add(1) == 1 {
					sendTool(w, mcp.ModelName("fixture", "question"), string(raw))
				} else {
					result := requestTool(req, "w")
					if result == nil || (tc.wantCalls == 0 && !strings.Contains(result.Content, "permission denied")) ||
						(tc.wantCalls == 1 && !strings.Contains(result.Content, "PRIVATE_REMOTE_RESULT")) {
						t.Error("model missing result", result)
					}
					stop(w)
				}
			}))
			defer srv.Close()
			args := []string{"-workdir", dir, "-mode", tc.mode, "-auto-compact=false"}
			if tc.single {
				args = append(args, "-prompt", "task")
			}
			if tc.yes {
				args = append(args, "-yes")
			}
			var out, errout bytes.Buffer
			code := runWithMCPFactory(args, strings.NewReader(tc.input), &out, &errout, envFor(srv.URL), nil, func(config.MCPServer) MCPLifecycle { return fake })
			wantCode, wantRequests := 0, int32(2)
			if tc.mode == "plan" {
				wantCode, wantRequests = 1, 1
			}
			if code != wantCode || requests.Load() != wantRequests || fake.calls != tc.wantCalls || fake.initializes != 1 || fake.closes != 1 {
				t.Fatal(code, requests.Load(), fake, errout.String())
			}
			display := out.String() + errout.String()
			if strings.Contains(display, "PRIVATE_REMOTE") || strings.ContainsRune(display, '\x1b') || strings.ContainsRune(display, '\u202e') {
				t.Fatal("untrusted output leaked", display)
			}
			if !tc.single && !tc.yes && (!strings.Contains(display, `service="fixture" origin="https://fixture.example" tool="question"`) || !strings.Contains(display, `owner/repo`) || !strings.Contains(display, `\u202econcealed`)) {
				t.Fatal("missing safe actual outgoing authorization", display)
			}
			store := openCLISession(t, dir, "")
			if len(store.Pending()) != 0 {
				t.Fatal("pending call leaked")
			}
		})
	}
}

func TestCLIMCPSafeDisplayAndHelp(t *testing.T) {
	for _, text := range []string{"\x1b[2J\n\r\t\\\"\u202e\u2028", strings.Repeat("中", 16000), strings.Repeat("\x01", 16000)} {
		safe := boundedTerminalString(text)
		if len(safe) > 2064 || !strings.HasPrefix(safe, `"`) || !strings.HasSuffix(safe, `"`) {
			t.Fatal("display not bounded", len(safe))
		}
		for _, r := range safe {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' {
				t.Fatal("raw control in display", safe)
			}
		}
	}
	for _, raw := range []string{`{"error":"PRIVATE header session \u001b"}`, `{"isError":true}`, "PRIVATE malformed", strings.Repeat("x", mcp.MaxResultJSONBytes+1)} {
		if got := mcpResultCategory(raw); got != "call_failed" && got != "invalid_result" {
			t.Fatal("non-fixed classification", got)
		}
	}
	for _, args := range [][]string{{"-h"}, {"-help"}, {"-mcp-config", "missing", "-h"}} {
		var out, errout bytes.Buffer
		code := runWithMCPFactory(args, strings.NewReader(""), &out, &errout, func(string) string { return "" }, nil, func(config.MCPServer) MCPLifecycle {
			t.Fatal("help constructed client")
			return nil
		})
		for _, fragment := range []string{"-mcp-config PATH", "startup CWD", "<=300s", "Metadata", "plan mode", "ordinary authorization", "DeepSeek", "current configuration"} {
			if code != 0 || !strings.Contains(out.String(), fragment) {
				t.Fatal("help missing", fragment, code, out.String())
			}
		}
	}
}

func TestCLIOrdinaryModelErrorsAreSafeAndBounded(t *testing.T) {
	for _, body := range []string{
		"untrusted-error\x1b[2J\x1b[H\nforged line\r\t\u202e\u2028",
		strings.Repeat("\x1b", 16000),
		strings.Repeat("中", 16000),
	} {
		t.Run(fmt.Sprintf("bytes-%d", len(body)), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, body)
			}))
			defer srv.Close()
			var out, errout bytes.Buffer
			code := run(
				[]string{"-workdir", t.TempDir(), "-prompt", "test"},
				strings.NewReader(""), &out, &errout, envFor(srv.URL), nil,
			)
			// Session diagnostics are separate trusted output, not part of the
			// bounded model error display.
			_, display, found := strings.Cut(errout.String(), "Turn stopped: ")
			if code != 1 || !found || !strings.HasPrefix(display, `"HTTP 503:`) || len(display) > 2100 {
				t.Fatalf("ordinary error display: code=%d bytes=%d stderr=%q", code, len(display), display)
			}
			for _, r := range strings.TrimSuffix(display, "\n") {
				if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
					t.Fatalf("raw terminal control U+%04X", r)
				}
			}
			if len(body) > 2048 && !strings.Contains(display, "...[truncated]") {
				t.Fatal("long error was not visibly truncated")
			}
		})
	}
}

func TestCLIMCPRestoreUsesCurrentConfig(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			dir := t.TempDir()
			s, err := session.Open(filepath.Join(dir, "remote.jsonl"), dir, "restored-model")
			if err != nil {
				t.Fatal(err)
			}
			call := deepseek.ToolCall{ID: "pending", Type: "function", Function: deepseek.FunctionCall{
				Name: "deepwiki_ask_wiki_question", Arguments: `{"repoName":"owner/repo","question":"historical question"}`,
			}}
			for _, message := range []deepseek.Message{{Role: "system", Content: "historical system"},
				{Role: "user", Content: "historical task"}, {Role: "assistant", ToolCalls: []deepseek.ToolCall{call}}} {
				if err := s.Append(message); err != nil {
					t.Fatal(err)
				}
			}
			path := s.Path
			s.Close()
			var modelCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				modelCalls.Add(1)
				t.Error("restore/metadata must not call model")
				stop(w)
			}))
			defer srv.Close()
			fake, constructors := &cliFakeRemote{}, 0
			if enabled {
				writeCLIConfig(t, dir, "7s")
			}
			args := []string{"-workdir", dir, "-session", path, "-yes"}
			var out, errout bytes.Buffer
			code := runWithMCPFactory(args, strings.NewReader("/help\n/exit\n"), &out, &errout, envFor(srv.URL), nil, func(server config.MCPServer) MCPLifecycle {
				constructors++
				if server.Timeout != 7*time.Second {
					t.Error("current timeout lost", server.Timeout)
				}
				return fake
			})
			want := 0
			if enabled {
				want = 1
			}
			if code != 0 || constructors != want || fake.initializes != want || fake.closes != want || fake.calls != 0 || modelCalls.Load() != 0 {
				t.Fatal("restored historical connection/replayed call", code, fake, errout.String())
			}
			restored := openCLISession(t, dir, path)
			if len(restored.Pending()) != 0 || len(restored.Load()) != 4 || !strings.Contains(restored.Load()[3].Content, "interrupted") {
				t.Fatal("pending restore not interrupted", restored.Load())
			}
			if !strings.Contains(out.String(), "-mcp-config PATH") {
				t.Fatal("interactive help missing MCP")
			}
		})
	}
}

func TestCLIMCPRecoveredPlanApproval(t *testing.T) {
	for _, action := range []string{"idle yes", "approve denied", "approve yes"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			path := seedAwaitingSession(t, dir)
			fake := &cliFakeRemote{}
			writeCLIConfig(t, dir, "60s")
			var modelCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if modelCalls.Add(1) == 1 {
					sendTool(w, mcp.ModelName("fixture", "lookup"), `{"repoName":"owner/repo"}`)
				} else {
					stop(w)
				}
			}))
			defer srv.Close()
			args := []string{"-workdir", dir, "-session", path, "-auto-compact=false"}
			input, wantModels, wantCalls := "/exit\n", int32(0), 0
			switch action {
			case "idle yes":
				args = append(args, "-yes")
			case "approve denied":
				input, wantModels = "/execute\nn\n/exit\n", 2
			case "approve yes":
				args = append(args, "-yes")
				input, wantModels, wantCalls = "/execute\n/exit\n", 2, 1
			}
			var out, errout bytes.Buffer
			code := runWithMCPFactory(args, strings.NewReader(input), &out, &errout, envFor(srv.URL), nil, func(config.MCPServer) MCPLifecycle { return fake })
			if code != 0 || modelCalls.Load() != wantModels || fake.calls != wantCalls || fake.initializes != 1 || fake.closes != 1 {
				t.Fatal("restored approval/auth boundary", code, fake, errout.String())
			}
			store := openCLISession(t, dir, path)
			if action == "idle yes" && store.LatestWorkflow().Phase != session.PhaseAwaitingApproval {
				t.Fatal("-yes approved plan")
			}
		})
	}
}

func TestCLIMCPCallCancelAndFreshCleanup(t *testing.T) {
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			dir := t.TempDir()
			signals := make(chan os.Signal, 1)
			fake := &cliFakeRemote{}
			writeCLIConfig(t, dir, "60s")
			var callContext context.Context
			fake.call = func(ctx context.Context, _, _ string) (mcp.Result, error) {
				callContext = ctx
				signals <- sig
				<-ctx.Done()
				return mcp.Result{}, fmt.Errorf("PRIVATE call/session error: %w", ctx.Err())
			}
			fake.close = func(ctx context.Context) error {
				if ctx.Err() != nil || callContext == nil || callContext.Err() == nil {
					t.Error("cleanup not fresh after canceled call")
				}
				return nil
			}
			var modelCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if modelCalls.Add(1) != 1 {
					t.Error("canceled remote call retried model")
				}
				sendTool(w, mcp.ModelName("fixture", "contents"), `{"repoName":"owner/repo"}`)
			}))
			defer srv.Close()
			var out, errout bytes.Buffer
			code := runWithMCPFactory([]string{"-workdir", dir, "-prompt", "task", "-yes"},
				strings.NewReader(""), &out, &errout, envFor(srv.URL), signals, func(config.MCPServer) MCPLifecycle { return fake })
			if code != 1 || fake.calls != 1 || fake.closes != 1 || modelCalls.Load() != 1 || strings.Contains(out.String()+errout.String(), "PRIVATE") {
				t.Fatal("cancel replay/leak", code, fake, errout.String())
			}
			store := openCLISession(t, dir, "")
			if len(store.Pending()) != 0 {
				t.Fatal("canceled call left pending")
			}
		})
	}
}

func TestCLIMCPNilFactoryStops(t *testing.T) {
	dir := t.TempDir()
	writeCLIConfig(t, dir, "60s")
	var out, errout bytes.Buffer
	code := runWithMCPFactory([]string{"-workdir", dir}, strings.NewReader("/exit\n"), &out, &errout,
		envFor("http://127.0.0.1:1"), nil, func(config.MCPServer) MCPLifecycle { return nil })
	if code != 1 || !strings.Contains(errout.String(), "initialization_failed") {
		t.Fatal(code, errout.String())
	}
	openCLISession(t, dir, "")
}

func TestCLIMCPMultiServiceFailureCleanupAndDisabled(t *testing.T) {
	for _, failure := range []string{"none", "init", "metadata", "typed-nil"} {
		t.Run(failure, func(t *testing.T) {
			dir := t.TempDir()
			raw := `{"mcpServers":{"zdisabled":{"type":"http","url":"https://disabled.example","disabled":true},"beta":{"type":"http","url":"https://beta.example"},"alpha":{"type":"http","url":"https://alpha.example"}}}`
			if err := os.WriteFile(filepath.Join(dir, "mcp.json"), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			var order []string
			var out, errout bytes.Buffer
			code := runWithMCPFactory([]string{"-workdir", dir}, strings.NewReader("/new\n/exit\n"), &out, &errout, envFor("http://127.0.0.1:1"), nil, func(s config.MCPServer) MCPLifecycle {
				order = append(order, "new:"+s.ID)
				if s.ID == "zdisabled" {
					t.Fatal("disabled service constructed")
				}
				if failure == "typed-nil" && s.ID == "beta" {
					return (*cliFakeRemote)(nil)
				}
				f := &cliFakeRemote{defs: []deepseek.ToolDefinition{}}
				f.init = func(context.Context) error {
					order = append(order, "init:"+s.ID)
					if failure == "init" && s.ID == "beta" {
						return errors.New("SECRET partial session")
					}
					return nil
				}
				if failure == "metadata" && s.ID == "beta" {
					f.defs = []deepseek.ToolDefinition{{Type: "function"}}
				}
				f.close = func(ctx context.Context) error {
					order = append(order, "close:"+s.ID)
					if ctx.Err() != nil {
						t.Error("cleanup inherited cancellation")
					}
					if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 3*time.Second {
						t.Error("unbounded cleanup")
					}
					return nil
				}
				return f
			})
			want := []string{"new:alpha", "init:alpha", "new:beta", "init:beta", "close:beta", "close:alpha"}
			if failure == "typed-nil" {
				want = []string{"new:alpha", "init:alpha", "new:beta", "close:alpha"}
			}
			wantCode := 1
			if failure == "none" {
				wantCode = 0
			}
			if code != wantCode || !reflect.DeepEqual(order, want) || strings.Contains(out.String()+errout.String(), "SECRET") {
				t.Fatal(code, order, errout.String())
			}
		})
	}
}

func TestCLIMCPInvalidConfigBeforeSessionOrNetwork(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "should-not-exist.jsonl")
	if err := os.WriteFile(filepath.Join(dir, "mcp.json"), []byte(`{"mcpServers":{"bad":{"type":"http","url":"https://SECRET@example.com"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := runWithMCPFactory([]string{"-workdir", dir, "-session", path}, strings.NewReader(""), &out, &out, envFor("http://127.0.0.1:1"), nil, func(config.MCPServer) MCPLifecycle { t.Fatal("invalid config constructed client"); return nil })
	if _, err := os.Stat(path); !os.IsNotExist(err) || code != 2 || strings.Contains(out.String(), "SECRET") {
		t.Fatal(code, out.String(), err)
	}
}

func TestCLIActualMultiHTTPServicesAndHeaderIsolation(t *testing.T) {
	dir := t.TempDir()
	servers := map[string]any{}
	var initializes [2]atomic.Int32
	var calls [2]atomic.Int32
	var deletes [2]atomic.Int32
	for i, id := range []string{"alpha", "beta"} {
		i, id := i, id
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "SECRET_"+id {
				t.Error("cross-service credentials")
			}
			if r.Method == http.MethodDelete {
				deletes[i].Add(1)
				w.WriteHeader(204)
				return
			}
			var req struct {
				ID     uint64          `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			w.Header().Set("Content-Type", "application/json")
			result := ""
			switch req.Method {
			case "initialize":
				initializes[i].Add(1)
				w.Header().Set("Mcp-Session-Id", "session-"+id)
				result = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"untrusted","version":"1"},"instructions":"SECRET_IGNORE"}`
				if bytes.Contains(req.Params, []byte(dir)) || bytes.Contains(req.Params, []byte("question")) {
					t.Error("task data during startup")
				}
			case "notifications/initialized":
				w.WriteHeader(202)
				return
			case "tools/list":
				result = `{"tools":[{"name":"lookup","description":"remote data","inputSchema":{"type":"object","properties":{"value":{"type":"string","minLength":2}}}}]}`
			case "tools/call":
				calls[i].Add(1)
				var params struct {
					Name      string            `json:"name"`
					Arguments map[string]string `json:"arguments"`
				}
				json.Unmarshal(req.Params, &params)
				if params.Name != "lookup" || params.Arguments["value"] != id {
					t.Error("wrong exact route")
				}
				result = `{"content":[],"structuredContent":{"service":"` + id + `","count":1}}`
			default:
				t.Error("unexpected method")
				w.WriteHeader(500)
				return
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, req.ID, result)
		}))
		t.Cleanup(s.Close)
		servers[id] = map[string]any{"type": "http", "url": s.URL, "headers": map[string]string{"Authorization": "SECRET_" + id}}
	}
	b, _ := json.Marshal(map[string]any{"mcpServers": servers})
	if err := os.WriteFile(filepath.Join(dir, "mcp.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte("SECRET")) || bytes.Contains(body, []byte("Authorization")) {
			t.Error("headers/instructions entered model request")
		}
		var req deepseek.Request
		json.Unmarshal(body, &req)
		switch requests.Add(1) {
		case 1:
			sendTool(w, mcp.ModelName("alpha", "lookup"), `{"value":"alpha"}`)
		case 2:
			result := requestTool(req, "w")
			if result == nil || !strings.Contains(result.Content, `"source":"alpha"`) {
				t.Error("alpha result absent")
			}
			sendTool(w, mcp.ModelName("beta", "lookup"), `{"value":"beta"}`)
		default:
			stop(w)
		}
	}))
	defer model.Close()
	var out, errout bytes.Buffer
	code := run([]string{"-workdir", dir, "-prompt", "question", "-yes"}, strings.NewReader(""), &out, &errout, envFor(model.URL), nil)
	if code != 0 || requests.Load() != 3 {
		t.Fatal(code, errout.String())
	}
	for i := 0; i < 2; i++ {
		if initializes[i].Load() != 1 || calls[i].Load() != 1 || deletes[i].Load() != 1 {
			t.Fatal("service lifecycle", i)
		}
	}
	if strings.Contains(out.String()+errout.String(), "SECRET") {
		t.Fatal("credential diagnostic")
	}
	store := openCLISession(t, dir, "")
	history, _ := json.Marshal(store.Load())
	metadata, _ := json.Marshal(store.Metadata)
	if bytes.Contains(history, []byte("SECRET")) || bytes.Contains(metadata, []byte("SECRET")) {
		t.Fatal("credential persistence")
	}
}

func TestCLIActualSessionProtection(t *testing.T) {
	for _, location := range []string{"explicit", "default hardlink"} {
		for _, name := range []string{"write", "edit"} {
			t.Run(location+"/"+name, func(t *testing.T) {
				dir := t.TempDir()
				path := ""
				if location == "explicit" {
					path = filepath.Join(dir, "active.jsonl")
				}
				store, err := session.Open(path, dir, "m")
				if err != nil {
					t.Fatal(err)
				}
				path = store.Path
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				target := path
				if location == "default hardlink" {
					target = filepath.Join(dir, "alias.jsonl")
					if err := os.Link(path, target); err != nil {
						t.Fatal(err)
					}
				}
				target, err = filepath.Rel(dir, target)
				if err != nil {
					t.Fatal(err)
				}
				var count atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var req deepseek.Request
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if count.Add(1) == 1 {
						a := map[string]any{"path": target, "content": "overwritten"}
						if name == "edit" {
							a = map[string]any{"path": target, "old_text": "metadata", "new_text": "overwritten"}
						}
						args, _ := json.Marshal(a)
						chunk := map[string]any{"choices": []any{map[string]any{
							"index": 0, "finish_reason": "tool_calls",
							"delta": map[string]any{"tool_calls": []any{map[string]any{
								"index": 0, "id": "w", "type": "function",
								"function": deepseek.FunctionCall{Name: name, Arguments: string(args)},
							}}},
						}}}
						b, _ := json.Marshal(chunk)
						fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
					} else {
						last := requestTool(req, "w")
						if last == nil || !strings.Contains(last.Content, "session file is protected") {
							t.Errorf("missing protected tool result: %+v", last)
						}
						stop(w)
					}
				}))
				defer srv.Close()
				var out, errout bytes.Buffer
				code := run([]string{"-workdir", dir, "-session", path, "-prompt", "offline fixture", "-yes"},
					strings.NewReader(""), &out, &errout, envFor(srv.URL), nil)
				if code != 0 || count.Load() != 2 {
					t.Fatal(code, count.Load(), errout.String())
				}
				store, err = session.Open(path, dir, "m")
				if err != nil {
					t.Fatal("session corrupted or lock leaked:", err)
				}
				defer store.Close()
				if len(store.Pending()) != 0 || len(store.Load()) != 5 {
					t.Fatal("invalid persisted history", store.Load())
				}
			})
		}
	}
}

func TestCLICanonicalToolPlanDisplay(t *testing.T) {
	for _, content := range []string{"", "这是不同的assistant content，不是待批方案"} {
		t.Run(fmt.Sprintf("content=%t", content != ""), func(t *testing.T) {
			dir := t.TempDir()
			plan := "实际方案\n检查、实现、验证\n" + strings.Repeat("x", (32<<10)-len("实际方案\n检查、实现、验证\n尾部")) + "尾部"
			argsJSON, _ := json.Marshal(map[string]string{"plan": plan})
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if content != "" {
					b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]string{"content": content}}}})
					fmt.Fprintf(w, "data: %s\n\n", b)
				}
				sendTool(w, "propose_plan", string(argsJSON))
			}))
			defer srv.Close()
			var out, errout bytes.Buffer
			code := run([]string{"-workdir", dir, "-prompt", "task", "-yes"},
				strings.NewReader("/execute\n"), &out, &errout, envFor(srv.URL), nil)
			display := errout.String()
			start := strings.Index(display, "Canonical plan (")
			end := strings.Index(display, "End canonical plan.")
			hint := strings.Index(display, "Plan awaiting approval.")
			if code != 0 || calls.Load() != 1 || start < 0 || end < start || hint < end ||
				!strings.Contains(display[start:end], plan) || (content != "" && strings.Contains(display[start:end], content)) {
				t.Fatal("canonical plan not fully displayed before approval", code, calls.Load())
			}
			s := openCLISession(t, dir, "")
			if s.LatestWorkflow().Phase != session.PhaseAwaitingApproval || len(s.Load()) != 4 {
				t.Fatal("display requested model or fabricated stop")
			}
		})
	}
}

type planOrderedInput struct {
	t       *testing.T
	out     *planOutput
	content string
	read    atomic.Bool
	input   *strings.Reader
}

type planOutput struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *planOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *planOutput) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

func (r *planOrderedInput) Read(p []byte) (int, error) {
	if !r.read.Load() && !strings.Contains(r.out.String(), r.content+"\nEnd canonical plan.\nPlan awaiting approval.") {
		r.t.Error("input read before complete recovered plan and approval notice")
	}
	r.read.Store(true)
	return r.input.Read(p)
}

func TestCLIRecoveredPlanDisplayBeforeInputAndExecution(t *testing.T) {
	for _, approve := range []bool{false, true} {
		t.Run(fmt.Sprint(approve), func(t *testing.T) {
			dir := t.TempDir()
			path := seedAwaitingSession(t, dir)
			var out bytes.Buffer
			var errout planOutput
			input := &planOrderedInput{t: t, out: &errout, content: "original plan", input: strings.NewReader("/exit\n")}
			if approve {
				input.input = strings.NewReader("/execute\n/exit\n")
			}
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if !input.read.Load() {
					t.Error("execution requested before displayed-plan input")
				}
				stop(w)
			}))
			defer srv.Close()
			code := run([]string{"-workdir", dir, "-session", path, "-yes", "-auto-compact=false"},
				input, &out, &errout, envFor(srv.URL), nil)
			want := int32(0)
			if approve {
				want = 1
			}
			if code != 0 || calls.Load() != want {
				t.Fatal(code, calls.Load(), errout.String())
			}
		})
	}
}

type failingPlanLog struct {
	agent.Log
	err error
}

func (s failingPlanLog) PlanText(session.PlanReference) (string, error) {
	return "", s.err
}

type displayCountingModel struct{ requests int }

func (m *displayCountingModel) Stream(context.Context, []deepseek.Message, []deepseek.ToolDefinition, func(string)) (deepseek.Response, error) {
	m.requests++
	return deepseek.Response{}, errors.New("unexpected request")
}

type planFailWriter struct{}

func (planFailWriter) Write([]byte) (int, error) {
	return 0, errors.New("PRIVATE output failure")
}

func TestCLIPlanDisplayOutputFailure(t *testing.T) {
	dir := t.TempDir()
	path := seedAwaitingSession(t, dir)
	s := openCLISession(t, dir, path)
	registry, err := tools.New(dir, time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	model := &displayCountingModel{}
	a := &agent.Agent{Store: s, Tools: registry, Model: model}
	registry.SetBusinessAllowed(true)
	if err := displayAwaitingPlan(a, planFailWriter{}); !errors.Is(err, errInvalidPlan) ||
		err.Error() != errInvalidPlan.Error() || model.requests != 0 {
		t.Fatal("failed display must not allow blind approval or leak writer error", err)
	}
}

func TestCLIPlanReadFailureLocksDisplayAndExecution(t *testing.T) {
	dir := t.TempDir()
	path := seedAwaitingSession(t, dir)
	s := openCLISession(t, dir, path)
	registry, err := tools.New(dir, time.Second, func(context.Context, deepseek.ToolCall) bool {
		t.Error("locked tool requested authorization")
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	model := &displayCountingModel{}
	a := &agent.Agent{Store: failingPlanLog{Log: s, err: errors.New("PRIVATE arbitrary plan error \x1b[2J")}, Tools: registry, Model: model}
	for _, execute := range []bool{false, true} {
		registry.SetBusinessAllowed(true)
		var out bytes.Buffer
		var got error
		if execute {
			got = executePlan(context.Background(), a)
		} else {
			got = displayAwaitingPlan(a, &out)
		}
		if !errors.Is(got, errInvalidPlan) || got.Error() != errInvalidPlan.Error() ||
			turnStopReason(fmt.Errorf("PRIVATE: %w", got)) != errInvalidPlan.Error() ||
			out.Len() != 0 || model.requests != 0 || s.LatestWorkflow().Phase != session.PhaseAwaitingApproval {
			t.Fatal("invalid plan leaked or advanced approval", got, out.String(), model.requests)
		}
		result := registry.Execute(context.Background(), deepseek.ToolCall{ID: "write", Type: "function",
			Function: deepseek.FunctionCall{Name: "write", Arguments: `{"path":"blocked","content":"bad"}`}})
		if !strings.Contains(result, "error") {
			t.Fatal("business tool gate open", result)
		}
		if _, err := os.Stat(filepath.Join(dir, "blocked")); !os.IsNotExist(err) {
			t.Fatal("invalid plan allowed side effects", err)
		}
	}
}

func TestCLIPlanTerminalSafetyAndNoTruncation(t *testing.T) {
	text := "正常中文\n下一行\t\r\b\x00\x1b[2J\x7f\u0085\u009b31m\u202e伪装\u2066" + `\u001b` +
		strings.Repeat("正文", (deepseek.MaxResponse-256)/len("正文")) + "完整尾部"
	safe := terminalPlanText(text)
	if !strings.HasPrefix(safe, "正常中文\n下一行") || !strings.HasSuffix(safe, "完整尾部") ||
		!strings.Contains(safe, `\u0009\u000d\u0008\u0000\u001b[2J\u007f\u0085\u009b31m\u202e伪装\u2066\\u001b`) {
		t.Fatal("unsafe, unreadable or truncated plan")
	}
	for _, r := range safe {
		if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			t.Fatalf("terminal control survived: %U", r)
		}
	}
}

func TestCLIControlPlanDisplay(t *testing.T) {
	for _, tool := range []bool{false, true} {
		t.Run(fmt.Sprint(tool), func(t *testing.T) {
			dir := t.TempDir()
			plan := "中文方案\n下一行\x1b[2J\r伪装\u009b0m\u202e" + `\u001b` + "\n尾部"
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tool {
					args, _ := json.Marshal(map[string]string{"plan": plan})
					sendTool(w, "propose_plan", string(args))
				} else {
					b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
						"delta": map[string]string{"content": plan}, "finish_reason": "stop",
					}}})
					fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
				}
			}))
			defer srv.Close()
			var out, errout bytes.Buffer
			if code := run([]string{"-workdir", dir, "-mode", "plan", "-prompt", "task"},
				strings.NewReader(""), &out, &errout, envFor(srv.URL), nil); code != 0 || calls.Load() != 1 {
				t.Fatal(code, calls.Load(), errout.String())
			}
			if !strings.Contains(errout.String(), terminalPlanText(plan)+"\nEnd canonical plan.") {
				t.Fatal("canonical control plan not safely shown", errout.String())
			}
			for _, text := range []string{out.String(), errout.String()} {
				for _, r := range text {
					if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
						t.Fatalf("CLI emitted terminal control %U", r)
					}
				}
			}
		})
	}
}

func TestCLIRecoveredLargeStopPlanNotTruncated(t *testing.T) {
	dir := t.TempDir()
	plan := "多行中文\n" + strings.Repeat("正文\n", (deepseek.MaxResponse-256)/len("正文\n")) + "完整尾部"
	path := seedAwaitingPlan(t, dir, false, plan)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		stop(w)
	}))
	defer srv.Close()
	var out, errout bytes.Buffer
	if code := run([]string{"-workdir", dir, "-session", path, "-yes"},
		strings.NewReader("/exit\n"), &out, &errout, envFor(srv.URL), nil); code != 0 || calls.Load() != 0 {
		t.Fatal(code, calls.Load())
	}
	if !strings.Contains(errout.String(), plan+"\nEnd canonical plan.\nPlan awaiting approval.") {
		t.Fatal("large assistant_stop plan silently truncated before approval")
	}
}

func TestCLIWrongSessionKeepsPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "script.sh")
	content := []byte("#!/bin/sh\nexit 0\n")
	if err := os.WriteFile(path, content, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0755); err != nil {
		t.Fatal(err)
	}
	var out, errout bytes.Buffer
	code := run([]string{"-workdir", dir, "-session", path, "-prompt", "offline fixture"},
		strings.NewReader(""), &out, &errout, envFor("http://127.0.0.1:1"), nil)
	if code != 1 || !strings.Contains(errout.String(), "corrupt session") {
		t.Fatal(code, errout.String())
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, content) || st.Mode().Perm() != 0755 {
		t.Fatalf("wrong -session changed file: mode=%o, error=%v", st.Mode().Perm(), err)
	}
}

func envFor(url string) func(string) string {
	return func(k string) string {
		return map[string]string{"DEEPSEEK_API_KEY": "fake", "DEEPSEEK_BASE_URL": url}[k]
	}
}

func navigationID(path string) string {
	return strings.TrimSuffix(filepath.Base(path), ".jsonl")
}

func defaultAwaitingSession(t *testing.T, dir, plan string) string {
	t.Helper()
	source := seedAwaitingPlan(t, dir, false, plan)
	dest, err := session.Open("", dir, "placeholder")
	if err != nil {
		t.Fatal(err)
	}
	path := dest.Path
	dest.Close()
	if err := os.Rename(source, path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCLINavigationPreservesPlansAndPreference(t *testing.T) {
	dir := t.TempDir()
	oldPath := defaultAwaitingSession(t, dir, "old pending plan")
	targetPath := defaultAwaitingSession(t, dir, "target pending plan")
	before, _ := os.ReadFile(oldPath)
	var requests []deepseek.Request
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req deepseek.Request
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()
		stop(w)
	}))
	defer srv.Close()
	input := "/new\n/mode\n/resume " + navigationID(oldPath) + "\n/mode\n/new\n/resume --session " + navigationID(targetPath) + "\n/mode\n/execute\nnext task\n/exit\n"
	var out, errout bytes.Buffer
	code := run([]string{"-workdir", dir, "-session", oldPath, "-mode", "execute", "-model", "startup", "-yes", "-auto-compact=false"},
		strings.NewReader(input), &out, &errout, envFor(srv.URL), nil)
	mu.Lock()
	defer mu.Unlock()
	if code != 0 || len(requests) != 2 || strings.Count(errout.String(), "old pending plan") != 2 ||
		!strings.Contains(errout.String(), "target pending plan") ||
		strings.Count(out.String(), "mode=execute phase=awaiting_approval") != 2 ||
		!strings.Contains(out.String(), "mode=execute phase=ready") {
		t.Fatal(code, len(requests), out.String(), errout.String())
	}
	if !strings.Contains(requests[0].Messages[0].Content, "phase=executing,") ||
		!strings.Contains(requests[0].Messages[len(requests[0].Messages)-1].Content, "target pending plan") ||
		!strings.Contains(requests[1].Messages[0].Content, "phase=direct_executing,") ||
		requests[0].Model != "fixture-model" {
		t.Fatal("approval/preference/model lost", requests)
	}
	after, _ := os.ReadFile(oldPath)
	if !bytes.Equal(before, after) {
		t.Fatal("switching canceled or rewrote the old pending plan")
	}
	for _, path := range []string{oldPath, targetPath} {
		s := openCLISession(t, dir, path)
		want := session.PhaseAwaitingApproval
		if path == targetPath {
			want = session.PhaseFinished
		}
		if s.LatestWorkflow().Phase != want {
			t.Fatal("wrong workflow", s.LatestWorkflow())
		}
	}
}

func TestCLINavigationMCPCallbacksAndLockRelease(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(t.TempDir(), "old.jsonl")
	target, err := session.Open("", dir, "target-model")
	if err != nil {
		t.Fatal(err)
	}
	targetPath := target.Path
	target.Close()
	fake := &cliFakeRemote{}
	writeCLIConfig(t, dir, "60s")
	constructed := 0
	var calls atomic.Int32
	var oldUnlocked, targetUnlocked atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req deepseek.Request
		json.NewDecoder(r.Body).Decode(&req)
		last := req.Messages[len(req.Messages)-1]
		if requestTool(req, "w") == nil {
			if !fake.ready {
				t.Error("switch closed the process remote client")
			}
			for path, observed := range map[string]*atomic.Bool{oldPath: &oldUnlocked, targetPath: &targetUnlocked} {
				// The original external session must unlock on first /new;
				// the default target must unlock on the final /new.
				if path == targetPath && !strings.Contains(last.Content, "third") {
					continue
				}
				s, err := session.OpenExisting(path, dir)
				if err != nil {
					t.Error("inactive store remains locked", path, err)
				} else {
					observed.Store(true)
					s.Close()
				}
			}
			sendTool(w, mcp.ModelName("fixture", "lookup"), `{"repoName":"owner/repo"}`)
		} else {
			stop(w)
		}
	}))
	defer srv.Close()
	input := "/new\nfirst\ny\n/resume --session " + navigationID(targetPath) + "\nsecond\nn\n/new\nthird\ny\n/exit\n"
	var out, errout bytes.Buffer
	code := runWithMCPFactory([]string{"-workdir", dir, "-session", oldPath},
		strings.NewReader(input), &out, &errout, envFor(srv.URL), nil,
		func(config.MCPServer) MCPLifecycle { constructed++; return fake })
	if code != 0 || constructed != 1 || fake.initializes != 1 || fake.closes != 1 || fake.calls != 2 || calls.Load() != 6 ||
		!oldUnlocked.Load() || !targetUnlocked.Load() ||
		strings.Count(errout.String(), `service="fixture"`) != 3 ||
		!strings.Contains(errout.String(), "permission_denied") {
		t.Fatal(code, constructed, fake, calls.Load(), out.String(), errout.String())
	}
	list, err := session.List(dir)
	if err != nil || len(list) != 3 {
		t.Fatal(list, err)
	}
	for _, item := range list {
		store := openCLISession(t, dir, item.Path)
		if len(store.Pending()) != 0 {
			t.Fatal("unpaired remote calls after navigation")
		}
	}
}

func TestCLINavigationInterruptedTarget(t *testing.T) {
	dir := t.TempDir()
	target, err := session.Open("", dir, "interrupted-model")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []deepseek.Message{
		{Role: "system", Content: "original system"},
		{Role: "user", Content: "original task"},
		{Role: "assistant", ToolCalls: []deepseek.ToolCall{{ID: "pending", Type: "function", Function: deepseek.FunctionCall{Name: "write", Arguments: `{"path":"must-not-exist","content":"x"}`}}}},
	} {
		if err := target.Append(m); err != nil {
			t.Fatal(err)
		}
	}
	path := target.Path
	target.Close()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var req deepseek.Request
		json.NewDecoder(r.Body).Decode(&req)
		result := requestTool(req, "pending")
		if result == nil || !strings.Contains(result.Content, "interrupted") || req.Model != "interrupted-model" {
			t.Error("pending history was replayed/lost", req)
		}
		stop(w)
	}))
	defer srv.Close()
	var out, errout bytes.Buffer
	input := "/resume " + navigationID(path) + "\nnext\n/exit\n"
	code := run([]string{"-workdir", dir, "-yes"}, strings.NewReader(input), &out, &errout, envFor(srv.URL), nil)
	if code != 0 || requests.Load() != 1 {
		t.Fatal(code, requests.Load(), errout.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "must-not-exist")); !os.IsNotExist(err) {
		t.Fatal("pending tool was replayed")
	}
}

func TestCLINavigationStructuredHistoryAndModels(t *testing.T) {
	for _, compacted := range []bool{false, true} {
		t.Run(fmt.Sprint(compacted), func(t *testing.T) {
			dir := t.TempDir()
			target, err := session.Open("", dir, "target-model")
			if err != nil {
				t.Fatal(err)
			}
			history := []deepseek.Message{
				{Role: "system", Content: "saved system"},
				{Role: "user", Content: "first\n用户\x1b[2J"},
				{Role: "assistant", ToolCalls: []deepseek.ToolCall{{ID: "saved-call", Type: "function", Function: deepseek.FunctionCall{Name: "read", Arguments: `{"path":"README.md"}`}}}},
				{Role: "tool", ToolCallID: "saved-call", Content: "saved result"},
				{Role: "assistant", Content: "old answer"},
			}
			for _, m := range history {
				if err := target.Append(m); err != nil {
					t.Fatal(err)
				}
			}
			if compacted {
				if err := target.AppendCompaction(session.Compaction{Version: 1, ThroughMessage: 4, Summary: "saved summary"}); err != nil {
					t.Fatal(err)
				}
			}
			targetPath := target.Path
			target.Close()
			os.WriteFile(filepath.Join(dir, "README.md"), []byte("initial context"), 0600)
			external := filepath.Join(t.TempDir(), "external.jsonl")
			var requests []deepseek.Request
			var mu sync.Mutex
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req deepseek.Request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				mu.Lock()
				requests = append(requests, req)
				n := len(requests)
				mu.Unlock()
				if n == 1 {
					// /new must regenerate context, while /resume uses the snapshot.
					if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("refreshed context"), 0600); err != nil {
						t.Error(err)
					}
				}
				stop(w)
			}))
			defer srv.Close()
			id := navigationID(targetPath)
			input := "external task\n/list\n/new\nnew task\n/resume " + id + "\n/list\n/resume --session " + id + ".jsonl\ncontinued task\n/exit\n"
			var out, errout bytes.Buffer
			code := run([]string{"-workdir", dir, "-session", external, "-model", "startup-model", "-auto-compact=false"},
				strings.NewReader(input), &out, &errout, envFor(srv.URL), nil)
			mu.Lock()
			defer mu.Unlock()
			if code != 0 || len(requests) != 3 {
				t.Fatal(code, len(requests), errout.String())
			}
			for i, want := range []string{"startup-model", "startup-model", "target-model"} {
				if requests[i].Model != want {
					t.Errorf("request %d model=%s want=%s", i, requests[i].Model, want)
				}
			}
			if !strings.Contains(requests[0].Messages[0].Content, "initial context") ||
				!strings.Contains(requests[1].Messages[0].Content, "refreshed context") {
				t.Fatal("new session did not refresh project context")
			}
			resumed := requests[2]
			checkRequestSystem(t, resumed.Messages[0], history[0], "auto_active")
			if compacted {
				if len(resumed.Messages) != 4 || !strings.Contains(resumed.Messages[1].Content, "saved summary") ||
					!reflect.DeepEqual(resumed.Messages[2], history[4]) {
					t.Fatal("lost checkpoint", resumed.Messages)
				}
			} else if !reflect.DeepEqual(resumed.Messages[1:len(history)], history[1:]) || len(resumed.Messages) != len(history)+1 {
				t.Fatal("history was not restored structurally", resumed.Messages)
			}
			if resumed.Messages[len(resumed.Messages)-1].Content != "continued task" {
				t.Fatal("navigation became a model prompt")
			}
			display := out.String()
			if !strings.Contains(display, "* "+boundedTerminalString(id)) ||
				!strings.Contains(display, boundedTerminalString(history[1].Content)) ||
				!strings.Contains(display, "Already in session:") ||
				strings.Contains(display, "external task") || strings.ContainsRune(display, '\x1b') {
				t.Fatal("invalid list/self resume output", display)
			}
			list, err := session.List(dir)
			if err != nil || len(list) != 2 {
				t.Fatal(list, err)
			}
			for _, item := range list {
				store := openCLISession(t, dir, item.Path)
				if item.Path == targetPath {
					if len(store.Load()) != len(history)+2 {
						t.Fatal("target log not appended", store.Load())
					}
				} else {
					ms := store.Load()
					if len(ms) != 3 || ms[1].Content != "new task" || ms[0].Content == requests[0].Messages[0].Content {
						t.Fatal("new log not independent", ms)
					}
				}
			}
			old := openCLISession(t, dir, external)
			if ms := old.Load(); len(ms) != 3 || ms[1].Content != "external task" {
				t.Fatal("external startup path changed", ms)
			}
		})
	}
}

func TestCLINavigationCommandsNoRequestsAndSafeList(t *testing.T) {
	dir := t.TempDir()
	target, err := session.Open("", dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	safePath := target.Path
	target.Close()
	path := filepath.Join(filepath.Dir(safePath), "unsafe\x1b[2J.jsonl")
	if err := os.Rename(safePath, path); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(filepath.Dir(path), "broken.jsonl")
	os.WriteFile(broken, []byte("broken\n"), 0600)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); stop(w) }))
	defer srv.Close()
	input := "/new extra\n/list extra\n/resume\n/resume --session\n/resume a b\n/resume --session a extra\n/list\n/new\n/list\n/help\n/exit\n"
	var out, errout bytes.Buffer
	code := run([]string{"-workdir", dir, "-session", path}, strings.NewReader(input), &out, &errout, envFor(srv.URL), nil)
	if code != 0 || requests.Load() != 0 || strings.Count(errout.String(), "Usage:") != 6 {
		t.Fatal(code, requests.Load(), out.String(), errout.String())
	}
	if !strings.Contains(out.String(), boundedTerminalString(navigationID(path))) ||
		!strings.Contains(out.String(), "(no user messages)") || !strings.Contains(out.String(), "[unreadable:") ||
		strings.ContainsRune(out.String(), '\x1b') {
		t.Fatal("unsafe/incomplete list", out.String())
	}
	openCLISession(t, dir, path)
	if len(boundedTerminalString(strings.Repeat("🙂\n", 2000))) > 2100 {
		t.Fatal("unbounded preview")
	}
	// An external startup log does not create or appear in the default directory.
	emptyDir := t.TempDir()
	out.Reset()
	errout.Reset()
	if code := run([]string{"-workdir", emptyDir, "-session", filepath.Join(t.TempDir(), "external.jsonl")},
		strings.NewReader("/list\n/exit\n"), &out, &errout, envFor(srv.URL), nil); code != 0 || !strings.Contains(out.String(), "No sessions.") {
		t.Fatal(code, out.String(), errout.String())
	}
	if _, err := os.Stat(filepath.Join(emptyDir, ".pigo")); !os.IsNotExist(err) {
		t.Fatal("list created default directory")
	}
}

func TestCLINavigationFailureKeepsActive(t *testing.T) {
	for _, failure := range []string{"missing", "locked", "corrupt", "empty", "workdir", "context", "resume context", "invalid ID", "directory"} {
		t.Run(failure, func(t *testing.T) {
			dir := t.TempDir()
			oldPath := filepath.Join(t.TempDir(), "active.jsonl")
			target, err := session.Open("", dir, "target-model")
			if err != nil {
				t.Fatal(err)
			}
			targetPath := target.Path
			if failure != "locked" {
				target.Close()
			} else {
				defer target.Close()
			}
			switch failure {
			case "missing":
				os.Remove(targetPath)
			case "corrupt":
				os.WriteFile(targetPath, []byte("broken\n"), 0600)
			case "empty":
				os.WriteFile(targetPath, nil, 0600)
			case "workdir":
				real, _ := filepath.EvalSymlinks(t.TempDir())
				b, _ := json.Marshal(session.Metadata{Version: 1, Workdir: real, Model: "m"})
				os.WriteFile(targetPath, []byte(`{"type":"metadata","metadata":`+string(b)+"}\n"), 0600)
			case "directory":
				os.Remove(targetPath)
				os.Mkdir(targetPath, 0700)
			}
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 && (failure == "context" || failure == "resume context") {
					// Existing active context remains usable; only a new Agent reads this.
					os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte{0xff}, 0600)
				}
				stop(w)
			}))
			defer srv.Close()
			command := "/resume " + navigationID(targetPath)
			if failure == "context" {
				command = "/new"
			} else if failure == "invalid ID" {
				command = "/resume ../outside"
			}
			var out, errout bytes.Buffer
			code := run([]string{"-workdir", dir, "-session", oldPath}, strings.NewReader("before\n"+command+"\nafter\n/exit\n"),
				&out, &errout, envFor(srv.URL), nil)
			if code != 0 || calls.Load() != 2 || !strings.Contains(errout.String(), "Session switch stopped:") {
				t.Fatal(code, calls.Load(), errout.String())
			}
			old := openCLISession(t, dir, oldPath)
			if ms := old.Load(); len(ms) != 5 || ms[1].Content != "before" || ms[3].Content != "after" {
				t.Fatal("failure replaced/poisoned active log", ms)
			}
			if failure == "missing" {
				if _, err := os.Stat(targetPath); !os.IsNotExist(err) {
					t.Fatal("resume created missing target")
				}
			}
			if failure == "context" || failure == "resume context" {
				paths, _ := filepath.Glob(filepath.Join(dir, ".pigo", "sessions", "*.jsonl"))
				for _, path := range paths {
					// Candidate construction failure must release its lock.
					s, err := session.OpenExisting(path, dir)
					if err != nil {
						t.Fatal("failed candidate lock leaked", err)
					}
					s.Close()
				}
			}
		})
	}
}
func stop(w http.ResponseWriter) {
	fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
}
func TestCLICommandsAndArgs(t *testing.T) {
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); stop(w) }))
	defer s.Close()
	for _, input := range []string{"/help\n/exit\n", "", "hello", "/help\n" + strings.Repeat("x", agent.MaxInput+1) + "\n/exit\n"} {
		var out, errout bytes.Buffer
		code := run([]string{"-workdir", t.TempDir()}, strings.NewReader(input), &out, &errout, envFor(s.URL), nil)
		if code != 0 {
			t.Fatal(code, errout.String())
		}
	}
	if requests.Load() != 1 {
		t.Fatal(requests.Load())
	}
	var out bytes.Buffer
	if code := run([]string{"-max-steps", "0"}, strings.NewReader(""), &out, &out, envFor(s.URL), nil); code != 2 {
		t.Fatal(code)
	}
	if code := run([]string{"-help"}, strings.NewReader(""), &out, &out, func(string) string { return "" }, nil); code != 0 {
		t.Fatal(code)
	}
	b := bufio.NewReader(strings.NewReader(strings.Repeat("x", agent.MaxInput) + "\r\nnext\n"))
	line, err := readLine(b)
	if err != nil || len(line) != agent.MaxInput {
		t.Fatal(len(line), err)
	}
	line, err = readLine(b)
	if line != "next" || err != nil {
		t.Fatal(line, err)
	}
}
func TestCLIAuthorizationAndResume(t *testing.T) {
	for _, tc := range []struct {
		prompt, yes bool
		input       string
		allowed     bool
	}{
		{true, false, "", false}, {true, true, "", true}, {false, false, "task\nn\n/exit\n", false}, {false, false, "task\ny\n/exit\n", true},
	} {
		var count atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req deepseek.Request
			json.NewDecoder(r.Body).Decode(&req)
			if count.Add(1) == 1 {
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"w\",\"type\":\"function\",\"function\":{\"name\":\"write\",\"arguments\":\"{\\\"path\\\":\\\"file\\\",\\\"content\\\":\\\"ok\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			} else {
				stop(w)
			}
		}))
		dir := t.TempDir()
		args := []string{"-workdir", dir}
		if tc.prompt {
			args = append(args, "-prompt", "task")
		}
		if tc.yes {
			args = append(args, "-yes")
		}
		var out, errout bytes.Buffer
		code := run(args, strings.NewReader(tc.input), &out, &errout, envFor(s.URL), nil)
		if code != 0 {
			t.Fatal(errout.String())
		}
		_, err := os.Stat(filepath.Join(dir, "file"))
		if (err == nil) != tc.allowed {
			t.Fatal(tc, err, errout.String())
		}
		if !strings.Contains(out.String(), "answer") {
			t.Fatal(out.String())
		}
		paths, _ := filepath.Glob(filepath.Join(dir, ".pigo/sessions/*.jsonl"))
		if len(paths) != 1 {
			t.Fatal(paths)
		}
		code = run([]string{"-workdir", dir, "-session", paths[0]}, strings.NewReader("/exit\n"), &out, &errout, envFor(s.URL), nil)
		if code != 0 {
			t.Fatal("resume", errout.String())
		}
		s.Close()
	}
}
func TestCLICancelAndRecover(t *testing.T) {
	for _, single := range []bool{true, false} {
		started := make(chan struct{}, 1)
		var calls atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			if calls.Add(1) == 1 {
				started <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-time.After(time.Second):
				}
			} else {
				stop(w)
			}
		}))
		signals := make(chan os.Signal, 2)
		dir := t.TempDir()
		args := []string{"-workdir", dir}
		input := strings.NewReader("first\nsecond\n/exit\n")
		if single {
			args = append(args, "-prompt", "first")
		}
		var out, errout bytes.Buffer
		go func() { <-started; signals <- os.Interrupt }()
		code := run(args, input, &out, &errout, envFor(s.URL), signals)
		if single && code != 1 || !single && (code != 0 || calls.Load() != 2) {
			t.Fatal(single, code, calls.Load(), errout.String())
		}
		if !strings.Contains(errout.String(), "Turn stopped") {
			t.Fatal(errout.String())
		}
		paths, _ := filepath.Glob(filepath.Join(dir, ".pigo/sessions/*.jsonl"))
		store, err := session.Open(paths[0], dir, "m")
		if err != nil {
			t.Fatal("lock leaked", err)
		}
		store.Close()
		s.Close()
	}
}
func TestIdleSignal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	state := &signalState{rootCancel: cancel}
	state.handle(os.Interrupt)
	if ctx.Err() == nil {
		t.Fatal("idle did not exit")
	}
}

const privateSummary = "PRIVATE_SUMMARY_MUST_NOT_REACH_TERMINAL"

func seedCompactSession(t *testing.T, dir string, size int) (string, []deepseek.Message) {
	t.Helper()
	s, err := session.Open(filepath.Join(dir, "history.jsonl"), dir, "fixture-model")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, m := range []deepseek.Message{
		{Role: "system", Content: "original system snapshot"},
		{Role: "user", Content: strings.Repeat("u", size)},
		{Role: "assistant", Content: strings.Repeat("a", size)},
	} {
		if err := s.Append(m); err != nil {
			t.Fatal(err)
		}
	}
	return s.Path, s.Load()
}

func compactArgs(dir, path string) []string {
	return []string{"-workdir", dir, "-session", path, "-compact-trigger", "20000", "-compact-target", "8000"}
}

func summaryStop(w http.ResponseWriter) {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"delta": map[string]string{"content": privateSummary}, "finish_reason": "stop",
	}}})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
}

func checkPrivateOutput(t *testing.T, out, errout *bytes.Buffer) {
	t.Helper()
	if strings.Contains(out.String()+errout.String(), privateSummary) {
		t.Fatal("summary leaked to terminal")
	}
}

func TestCLICompactionHelpAndNoop(t *testing.T) {
	for _, help := range []bool{true, false} {
		dir := t.TempDir()
		var out, errout bytes.Buffer
		args, input := []string{"-h"}, ""
		if !help {
			args, input = []string{"-workdir", dir}, "/help\n/compact\n/exit\n"
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("help/no-op contacted model")
			w.WriteHeader(500)
		}))
		code := run(args, strings.NewReader(input), &out, &errout, envFor(srv.URL), nil)
		srv.Close()
		if code != 0 {
			t.Fatal(code, errout.String())
		}
		for _, text := range []string{"/compact", "-auto-compact", "-compact-trigger", "-compact-target", "786432", "524288", "cost"} {
			if !strings.Contains(out.String(), text) {
				t.Fatalf("missing %q in help: %s", text, out.String())
			}
		}
		if !help {
			if !strings.Contains(errout.String(), "no new completed history") {
				t.Fatal(errout.String())
			}
			paths, _ := filepath.Glob(filepath.Join(dir, ".pigo/sessions/*.jsonl"))
			s, err := session.Open(paths[0], dir, "m")
			if err != nil {
				t.Fatal(err)
			}
			if len(s.Load()) != 1 || s.LatestCompaction() != nil {
				t.Fatal("commands entered history")
			}
			s.Close()
		}
	}
}

func TestCLICompactionConfigAndSinglePrompt(t *testing.T) {
	for _, mode := range []string{"auto prompt", "disabled prompt", "manual disabled", "high trigger", "small target", "defaults"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			size := 18000
			if mode == "defaults" {
				size = 400000
			}
			path, history := seedCompactSession(t, dir, size)
			var summaries, turns atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req deepseek.Request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				if req.Model != "fixture-model" {
					t.Error("resumed model not propagated", req.Model)
				}
				if len(req.Tools) == 0 {
					summaries.Add(1)
					if len(req.Messages) != 2 || req.Messages[0].Role != "system" {
						t.Error("invalid summary request")
					}
					summaryStop(w)
					return
				}
				turns.Add(1)
				checkRequestSystem(t, req.Messages[0], history[0], "auto_active")
				if mode == "auto prompt" || mode == "defaults" {
					if !strings.Contains(req.Messages[1].Content, privateSummary) {
						t.Error("normal request did not use checkpoint")
					}
				}
				stop(w)
			}))
			defer srv.Close()
			args := compactArgs(dir, path)
			input := ""
			switch mode {
			case "manual disabled":
				args = append(args, "-auto-compact=false")
				input = "/compact\n/compact\n/exit\n"
			case "disabled prompt":
				args = append(args, "-auto-compact=false", "-prompt", "next")
			case "high trigger":
				args = append(args, "-compact-trigger", "100000", "-prompt", "next")
			case "small target":
				args = append(args, "-compact-target", "1", "-prompt", "next")
			case "defaults":
				args = []string{"-workdir", dir, "-session", path, "-prompt", "next"}
			default:
				args = append(args, "-prompt", "next")
			}
			var out, errout bytes.Buffer
			wantCode := 0
			if mode == "small target" {
				wantCode = 1
			}
			if code := run(args, strings.NewReader(input), &out, &errout, envFor(srv.URL), nil); code != wantCode {
				t.Fatal(code, errout.String())
			}
			checkPrivateOutput(t, &out, &errout)
			s, err := session.Open(path, dir, "m")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			wantCheckpoint := mode == "auto prompt" || mode == "manual disabled" || mode == "defaults"
			if (s.LatestCompaction() != nil) != wantCheckpoint {
				t.Fatal("config/checkpoint mismatch", mode, errout.String())
			}
			if mode == "manual disabled" {
				if summaries.Load() != 1 || turns.Load() != 0 || !reflect.DeepEqual(s.Load(), history) ||
					!strings.Contains(errout.String(), "no-op") || strings.Contains(errout.String(), "Allow ") {
					t.Fatal("manual command changed history/authorization", errout.String())
				}
			} else if mode == "small target" {
				// Even the original system + dynamic defs/control + input exceeds
				// target=1. Fail before model/summary requests or user/workflow Sync.
				if turns.Load() != 0 || !reflect.DeepEqual(s.Load(), history) || s.LatestWorkflow() != nil {
					t.Fatal("irreducible workflow budget did not stop before persistence")
				}
			} else if turns.Load() != 1 || len(s.Load()) != len(history)+2 {
				t.Fatal("single prompt did not complete exactly one turn")
			}
			if !reflect.DeepEqual(s.Load()[0], history[0]) {
				t.Fatal("temporary control changed persisted system")
			}
			if mode == "auto prompt" && summaries.Load() != 1 {
				t.Fatal("auto did not summarize exactly once", summaries.Load())
			}
			if (mode == "disabled prompt" || mode == "high trigger") && summaries.Load() != 0 {
				t.Fatal("automatic switch/trigger not propagated")
			}
			if wantCheckpoint {
				for _, text := range []string{"[compact begin]", "[compact success]", "bytes ", "covered messages 2", "additional model API costs"} {
					if !strings.Contains(errout.String(), text) {
						t.Fatal("missing status", text, errout.String())
					}
				}
			}
			if mode == "small target" && (summaries.Load() != 0 || !strings.Contains(errout.String(), agent.ErrContextLimit.Error()) ||
				strings.Contains(errout.String(), "[compact begin]")) {
				t.Fatal("target not propagated", errout.String())
			}
		})
	}
}

func TestCLIManualSummaryFailureKeepsAuthorization(t *testing.T) {
	dir := t.TempDir()
	path, history := seedCompactSession(t, dir, 18000)
	var summaries, turns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req deepseek.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if len(req.Tools) == 0 {
			summaries.Add(1)
			// Stream private text but deliberately omit [DONE].
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\n", privateSummary)
		} else if turns.Add(1) == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"w\",\"type\":\"function\",\"function\":{\"name\":\"write\",\"arguments\":\"{\\\"path\\\":\\\"file\\\",\\\"content\\\":\\\"ok\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
		} else {
			result := requestTool(req, "w")
			if result == nil || !strings.Contains(result.Content, "denied") {
				t.Error("manual command changed tool authorization")
			}
			stop(w)
		}
	}))
	defer srv.Close()
	var out, errout bytes.Buffer
	args := append(compactArgs(dir, path), "-auto-compact=false")
	if code := run(args, strings.NewReader("/compact\ntask\nn\n/exit\n"), &out, &errout, envFor(srv.URL), nil); code != 0 {
		t.Fatal(code, errout.String())
	}
	checkPrivateOutput(t, &out, &errout)
	if summaries.Load() != 1 || turns.Load() != 2 || !strings.Contains(errout.String(), "[compact failure]") ||
		!strings.Contains(errout.String(), "Compaction stopped: summary failed") || !strings.Contains(errout.String(), "Allow write") {
		t.Fatal("failure did not allow subsequent authorized input", errout.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "file")); !os.IsNotExist(err) {
		t.Fatal("denied tool executed", err)
	}
	s, err := session.Open(path, dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.LatestCompaction() != nil || !reflect.DeepEqual(s.Load()[:len(history)], history) || s.Load()[len(history)].Content != "task" {
		t.Fatal("failed command polluted history")
	}
}

func TestCLIAutoSummaryHTTPFailure(t *testing.T) {
	for _, hardLimit := range []bool{false, true} {
		t.Run(fmt.Sprint(hardLimit), func(t *testing.T) {
			dir := t.TempDir()
			size := 18000
			if hardLimit {
				size = 600000
			}
			path, history := seedCompactSession(t, dir, size)
			var summaries, turns atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req deepseek.Request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if len(req.Tools) == 0 {
					summaries.Add(1)
					w.WriteHeader(http.StatusInternalServerError)
					fmt.Fprint(w, privateSummary)
				} else {
					turns.Add(1)
					checkRequestSystem(t, req.Messages[0], history[0], "auto_active")
					if !reflect.DeepEqual(req.Messages[1:len(history)], history[1:]) {
						t.Error("fallback did not preserve original view")
					}
					stop(w)
				}
			}))
			defer srv.Close()
			var out, errout bytes.Buffer
			code := run(append(compactArgs(dir, path), "-prompt", "next"),
				strings.NewReader(""), &out, &errout, envFor(srv.URL), nil)
			checkPrivateOutput(t, &out, &errout)
			wantCode, wantTurns := 0, int32(1)
			if hardLimit {
				wantCode, wantTurns = 1, 0
			}
			if code != wantCode || turns.Load() != wantTurns || summaries.Load() != 1 ||
				!strings.Contains(errout.String(), "[compact failure]") {
				t.Fatal(code, turns.Load(), summaries.Load(), errout.String())
			}
			s, err := session.Open(path, dir, "m")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if s.LatestCompaction() != nil || len(s.Load()) != len(history)+int(wantTurns)*2 {
				t.Fatal("summary HTTP failure modified checkpoint/history")
			}
		})
	}
}

func TestCLICompactionSignals(t *testing.T) {
	for _, mode := range []string{"manual interrupt", "manual term", "auto interrupt"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path, history := seedCompactSession(t, dir, 18000)
			started := make(chan struct{}, 1)
			var summaries, turns atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req deepseek.Request
				json.NewDecoder(r.Body).Decode(&req)
				if len(req.Tools) == 0 {
					summaries.Add(1)
					started <- struct{}{}
					select {
					case <-r.Context().Done():
					case <-time.After(time.Second):
					}
				} else {
					turns.Add(1)
					stop(w)
				}
			}))
			defer srv.Close()
			signals := make(chan os.Signal, 1)
			go func() {
				<-started
				if mode == "manual term" {
					signals <- syscall.SIGTERM
				} else {
					signals <- os.Interrupt
				}
			}()
			args := compactArgs(dir, path)
			input := "/compact\nnext\n/exit\n"
			if mode == "auto interrupt" {
				args = append(args, "-prompt", "next")
			} else {
				args = append(args, "-auto-compact=false")
			}
			var out, errout bytes.Buffer
			code := run(args, strings.NewReader(input), &out, &errout, envFor(srv.URL), signals)
			wantCode, wantTurns := 0, int32(0)
			if mode == "auto interrupt" {
				wantCode = 1
			} else if mode == "manual interrupt" {
				wantTurns = 1
			}
			if code != wantCode || turns.Load() != wantTurns || summaries.Load() != 1 ||
				!strings.Contains(errout.String(), "[compact failure]") || !strings.Contains(errout.String(), "canceled") {
				t.Fatal(code, turns.Load(), errout.String())
			}
			s, err := session.Open(path, dir, "m")
			if err != nil {
				t.Fatal("lock leaked", err)
			}
			defer s.Close()
			if s.LatestCompaction() != nil || len(s.Load()) != len(history)+int(wantTurns)*2 {
				t.Fatal("cancellation changed checkpoint/history")
			}
		})
	}
}

func TestSignalStateActiveAndIdle(t *testing.T) {
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		root, cancel := context.WithCancel(context.Background())
		state := &signalState{rootCancel: cancel}
		active, end := state.begin(root)
		state.handle(sig)
		if active.Err() == nil || (root.Err() != nil) != (sig == syscall.SIGTERM) {
			t.Fatal("incorrect active signal semantics", sig)
		}
		end()
		state.handle(os.Interrupt)
		if root.Err() == nil {
			t.Fatal("idle interrupt did not exit")
		}
		cancel()
	}
}

// Isolate RLIMIT_FSIZE and SIGXFSZ from the test runner. The actual session file
// remains readable, but the next append fails at the current file size.
func TestCLIPersistenceFailure(t *testing.T) {
	mode := os.Getenv("PIGO_TEST_DISKFAIL")
	if mode == "" {
		for _, mode := range []string{"manual", "auto", "turn", "mode", "plan", "execute"} {
			t.Run(mode, func(t *testing.T) {
				cmd := exec.Command(os.Args[0], "-test.run=^TestCLIPersistenceFailure$", "-test.count=1")
				cmd.Env = append(os.Environ(), "PIGO_TEST_DISKFAIL="+mode)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("disk failure subprocess: %v\n%s", err, output)
				}
			})
		}
		return
	}
	dir := t.TempDir()
	path, history := seedCompactSession(t, dir, 18000)
	control := mode == "mode" || mode == "plan" || mode == "execute"
	if control {
		path = seedAwaitingSession(t, dir)
		s, err := session.Open(path, dir, "m")
		if err != nil {
			t.Fatal(err)
		}
		history = s.Load()
		s.Close()
	}
	var originalLimit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &originalLimit); err != nil {
		t.Fatal(err)
	}
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)
	defer syscall.Setrlimit(syscall.RLIMIT_FSIZE, &originalLimit)
	if control {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		limit := originalLimit
		limit.Cur = uint64(st.Size())
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req deepseek.Request
		json.NewDecoder(r.Body).Decode(&req)
		calls.Add(1)
		st, err := os.Stat(path)
		if err != nil {
			t.Error(err)
			return
		}
		var limit syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
			t.Error(err)
			return
		}
		limit.Cur = uint64(st.Size())
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
			t.Error(err)
			return
		}
		if len(req.Tools) == 0 {
			summaryStop(w)
		} else {
			stop(w)
		}
	}))
	defer srv.Close()
	args := compactArgs(dir, path)
	input := "next\nmust not run\n/exit\n"
	if mode == "manual" {
		args = append(args, "-auto-compact=false")
		input = "/compact\nmust not run\n/exit\n"
	} else if mode == "turn" {
		args = append(args, "-auto-compact=false")
	} else if control {
		input = "/" + mode + "\nmust not run\n/exit\n"
		if mode == "mode" {
			input = "/mode execute\nmust not run\n/exit\n"
		}
	}
	var out, errout bytes.Buffer
	wantCalls := int32(1)
	if control {
		wantCalls = 0
	}
	if code := run(args, strings.NewReader(input), &out, &errout, envFor(srv.URL), nil); code != 1 ||
		calls.Load() != wantCalls || !strings.Contains(errout.String(), "session persistence failed") {
		t.Fatal(code, calls.Load(), errout.String())
	}
	checkPrivateOutput(t, &out, &errout)
	s, err := session.Open(path, dir, "m")
	if err != nil {
		t.Fatal("lock leaked or session damaged", err)
	}
	defer s.Close()
	wantMessages := len(history)
	if mode == "turn" {
		wantMessages++
	}
	if s.LatestCompaction() != nil || len(s.Load()) != wantMessages {
		t.Fatal("disk failure changed checkpoint or allowed subsequent input")
	}
	if control && s.LatestWorkflow().Phase != session.PhaseAwaitingApproval {
		t.Fatal("failed cancellation/approval published workflow", s.LatestWorkflow())
	}
}

func requestTool(req deepseek.Request, id string) *deepseek.Message {
	for i := range req.Messages {
		if req.Messages[i].Role == "tool" && req.Messages[i].ToolCallID == id {
			return &req.Messages[i]
		}
	}
	return nil
}

func checkRequestSystem(t *testing.T, got, original deepseek.Message, phase string) {
	t.Helper()
	// Only the program-generated suffix may differ; do not discard differences
	// elsewhere in the snapshot or accept a lost workflow control.
	prefix := original.Content + "\n\nTrusted current workflow control: "
	if !strings.HasPrefix(got.Content, prefix) || !strings.Contains(got.Content[len(original.Content):], "phase="+phase+",") {
		t.Errorf("invalid request-local control: %+v", got)
	}
	got.Content = original.Content
	if !reflect.DeepEqual(got, original) {
		t.Error("request changed system fields")
	}
}

func sendTool(w http.ResponseWriter, name, args string) {
	chunk := map[string]any{"choices": []any{map[string]any{
		"delta": map[string]any{"tool_calls": []any{map[string]any{
			"index": 0, "id": "w", "type": "function",
			"function": deepseek.FunctionCall{Name: name, Arguments: args},
		}}}, "finish_reason": "tool_calls",
	}}}
	b, _ := json.Marshal(chunk)
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
}

func openCLISession(t *testing.T, dir, path string) *session.Store {
	t.Helper()
	if path == "" {
		paths, err := filepath.Glob(filepath.Join(dir, ".pigo/sessions/*.jsonl"))
		if err != nil || len(paths) != 1 {
			t.Fatal(paths, err)
		}
		path = paths[0]
	}
	s, err := session.Open(path, dir, "m")
	if err != nil {
		t.Fatal("session damaged or lock leaked", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// A complete, already-synced plan, independent of a CLI/model request.
func seedAwaitingSession(t *testing.T, dir string) string {
	return seedAwaitingWithHistory(t, dir, false)
}

func seedAwaitingWithHistory(t *testing.T, dir string, history bool) string {
	return seedAwaitingPlan(t, dir, history, "original plan")
}

func seedAwaitingPlan(t *testing.T, dir string, history bool, plan string) string {
	t.Helper()
	s := openSeedStore(t, dir)
	defer s.Close()
	messages := []deepseek.Message{{Role: "system", Content: "fixture system"}}
	if history {
		messages = append(messages, deepseek.Message{Role: "user", Content: strings.Repeat("old question", 2000)},
			deepseek.Message{Role: "assistant", Content: strings.Repeat("old answer", 2000)})
	}
	userIndex := len(messages)
	messages = append(messages, deepseek.Message{Role: "user", Content: "original goal"})
	for _, m := range messages {
		if err := s.Append(m); err != nil {
			t.Fatal(err)
		}
	}
	w := session.Workflow{Version: 1, TaskID: 1, Mode: session.ModePlan, Phase: session.PhasePlanning, UserMessage: userIndex}
	if err := s.AppendWorkflow(w); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(deepseek.Message{Role: "assistant", Content: plan}); err != nil {
		t.Fatal(err)
	}
	w.Phase, w.Plan = session.PhaseAwaitingApproval, &session.PlanReference{Kind: "assistant_stop", AssistantMessage: userIndex + 1}
	if err := s.AppendWorkflow(w); err != nil {
		t.Fatal(err)
	}
	return s.Path
}

func openSeedStore(t *testing.T, dir string) *session.Store {
	t.Helper()
	s, err := session.Open(filepath.Join(dir, "await.jsonl"), dir, "fixture-model")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCLIModeCommandsNoRequests(t *testing.T) {
	for _, mode := range []string{"auto", "plan", "execute"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); stop(w) }))
			defer srv.Close()
			input := "/mode\n/mode invalid\n/mode auto extra\n/plan extra\n/execute extra\n/help extra\n/compact extra\n/exit extra\n/model\n/mode\n/mode plan\n/mode\n/plan\n/mode execute\n/mode\n/execute\n/help\n/exit\n"
			var out, errout bytes.Buffer
			code := run([]string{"-workdir", dir, "-mode", mode}, strings.NewReader(input), &out, &errout, envFor(srv.URL), nil)
			if code != 0 || calls.Load() != 0 || strings.Count(out.String(), "mode="+mode+" phase=ready") < 2 ||
				!strings.Contains(out.String(), "mode=plan phase=ready") ||
				!strings.Contains(out.String(), "mode=execute phase=ready") ||
				!strings.Contains(errout.String(), "no current plan awaiting approval") {
				t.Fatal(code, calls.Load(), out.String(), errout.String())
			}
			s := openCLISession(t, dir, "")
			if len(s.Load()) != 1 || s.LatestWorkflow() != nil {
				t.Fatal("control commands written as tasks", s.Load(), s.LatestWorkflow())
			}
			for _, text := range []string{"default auto", "does not guarantee", "/execute", "-yes", "-session"} {
				if !strings.Contains(out.String(), text) {
					t.Fatal("missing mode help", text)
				}
			}
		})
	}
}

func TestCLISingleModesAndPlanGate(t *testing.T) {
	for _, mode := range []string{"auto", "plan", "execute"} {
		for _, proposal := range []bool{false, true} {
			if mode == "execute" && proposal {
				continue
			}
			for _, yes := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/proposal=%t/yes=%t", mode, proposal, yes), func(t *testing.T) {
					dir := t.TempDir()
					var calls atomic.Int32
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						var req deepseek.Request
						if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
							t.Error(err)
						}
						n := calls.Add(1)
						want := []string{"read", "write", "edit", "bash"}
						if mode == "auto" {
							want = append(want, "propose_plan")
						} else if mode == "plan" {
							want = []string{"read", "propose_plan"}
						}
						var names []string
						for _, d := range req.Tools {
							names = append(names, d.Function.Name)
						}
						if !reflect.DeepEqual(names, want) {
							t.Error("wrong dynamic definitions", names, want)
						}
						if n == 1 && proposal {
							sendTool(w, "propose_plan", `{"plan":"inspect, implement, verify"}`)
						} else if n == 1 && mode != "plan" {
							sendTool(w, "write", `{"path":"file","content":"ok"}`)
						} else {
							if mode != "plan" {
								result := requestTool(req, "w")
								if result == nil || (!yes && !strings.Contains(result.Content, "denied")) {
									t.Error("missing ordinary authorization result", result)
								}
							}
							stop(w)
						}
					}))
					defer srv.Close()
					args := []string{"-workdir", dir, "-prompt", "task", "-mode", mode}
					if yes {
						args = append(args, "-yes")
					}
					var out, errout bytes.Buffer
					code := run(args, strings.NewReader("/execute\n"), &out, &errout, envFor(srv.URL), nil)
					await := proposal || mode == "plan"
					wantCalls := int32(2)
					if await {
						wantCalls = 1
					}
					if code != 0 || calls.Load() != wantCalls {
						t.Fatal(code, calls.Load(), errout.String())
					}
					s := openCLISession(t, dir, "")
					w := s.LatestWorkflow()
					if w == nil || w.Mode != session.Mode(mode) || (w.Phase == session.PhaseAwaitingApproval) != await || len(s.Pending()) != 0 {
						t.Fatal("unexpected persisted state", w)
					}
					realPath, pathErr := filepath.EvalSymlinks(s.Path)
					if pathErr != nil {
						t.Fatal(pathErr)
					}
					if await && (!strings.Contains(errout.String(), fmt.Sprintf("-session %q", realPath)) ||
						!strings.Contains(errout.String(), "/execute")) {
						t.Fatal("missing recovery hint", errout.String())
					}
					_, err := os.Stat(filepath.Join(dir, "file"))
					if (err == nil) != (yes && !await) {
						t.Fatal("plan gate or ordinary authorization bypassed", err)
					}
					if proposal && (len(s.Load()) != 4 || s.Load()[3].Role != "tool") {
						t.Fatal("proposal fabricated stop or extra turn", s.Load())
					}
				})
			}
		}
	}
}

func TestCLIRecoveredApprovalAndNextTaskPreference(t *testing.T) {
	for _, mode := range []string{"auto", "plan", "execute"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := seedAwaitingWithHistory(t, dir, true)
			var executions, next, summaries atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req deepseek.Request
				json.NewDecoder(r.Body).Decode(&req)
				if len(req.Tools) == 0 {
					summaries.Add(1)
					summaryStop(w)
				} else if strings.Contains(req.Messages[0].Content, "phase=executing,") {
					executions.Add(1)
					if !strings.Contains(req.Messages[len(req.Messages)-1].Content, `"task":"original goal"`) ||
						!strings.Contains(req.Messages[len(req.Messages)-1].Content, `"plan":"original plan"`) {
						t.Error("approval lost original goal/plan after compact")
					}
					if executions.Load() == 1 {
						sendTool(w, "write", `{"path":"approved","content":"ok"}`)
					} else {
						stop(w)
					}
				} else {
					next.Add(1)
					phase := map[string]string{"auto": "auto_active", "plan": "planning", "execute": "direct_executing"}[mode]
					if !strings.Contains(req.Messages[0].Content, "task_id=2, phase="+phase+",") {
						t.Error("next task inherited approval", req.Messages[0].Content)
					}
					stop(w)
				}
			}))
			defer srv.Close()
			var out, errout bytes.Buffer
			input := "/mode\n/mode bad\n/execute extra\n/plan extra\n/compact\n/mode\n/execute\n/mode\n/execute\nnext task\n/mode\n/exit\n"
			code := run([]string{"-workdir", dir, "-session", path, "-mode", mode, "-yes", "-auto-compact=false"},
				strings.NewReader(input), &out, &errout, envFor(srv.URL), nil)
			if code != 0 || executions.Load() != 2 || summaries.Load() != 1 || next.Load() != 1 ||
				strings.Count(out.String(), "mode="+mode+" phase=awaiting_approval") < 2 ||
				!strings.Contains(out.String(), "mode="+mode+" phase=finished") ||
				!strings.Contains(errout.String(), "no current plan awaiting approval") {
				t.Fatal(code, out.String(), errout.String(), executions.Load(), next.Load())
			}
			if b, err := os.ReadFile(filepath.Join(dir, "approved")); err != nil || string(b) != "ok" {
				t.Fatal("approved task not executed", err)
			}
			s := openCLISession(t, dir, path)
			users := 0
			for _, m := range s.Load() {
				if m.Role == "user" {
					users++
				}
			}
			w := s.LatestWorkflow()
			if users != 3 || w.TaskID != 2 || w.Mode != session.Mode(mode) || s.LatestCompaction() == nil {
				t.Fatal("approval created user task or changed preference", users, w)
			}
		})
	}
}

func TestCLISettingAndNewInputInvalidateAwait(t *testing.T) {
	for _, command := range []string{"/mode plan", "/mode auto", "/mode execute", "/plan", "replacement"} {
		t.Run(command, func(t *testing.T) {
			dir := t.TempDir()
			path := seedAwaitingSession(t, dir)
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); stop(w) }))
			defer srv.Close()
			var out, errout bytes.Buffer
			input := command + "\n/execute\n/exit\n"
			if command == "replacement" {
				input = command + "\n/exit\n"
			}
			code := run([]string{"-workdir", dir, "-session", path, "-mode", "plan"}, strings.NewReader(input),
				&out, &errout, envFor(srv.URL), nil)
			wantCalls := int32(0)
			if command == "replacement" {
				wantCalls = 1
			}
			if code != 0 || calls.Load() != wantCalls {
				t.Fatal(code, calls.Load(), errout.String())
			}
			s := openCLISession(t, dir, path)
			w := s.LatestWorkflow()
			if command == "replacement" {
				if w.TaskID != 2 || w.Phase != session.PhaseAwaitingApproval || w.UserMessage != 3 {
					t.Fatal("new task did not replace old approval", w)
				}
			} else if w.TaskID != 1 || w.Phase != session.PhaseCanceled || len(s.Load()) != 3 {
				t.Fatal("setting did not durably cancel awaiting plan", w)
			}
			if command != "replacement" && !strings.Contains(errout.String(), "no current plan awaiting approval") {
				t.Fatal("canceled plan still approvable", errout.String())
			}
			raw, err := os.ReadFile(path)
			if err != nil || !bytes.Contains(raw, []byte(`"phase":"canceled"`)) {
				t.Fatal("missing synced cancellation", err)
			}
		})
	}
}

func TestCLIApprovalSignals(t *testing.T) {
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			dir := t.TempDir()
			path := seedAwaitingSession(t, dir)
			started := make(chan struct{})
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				calls.Add(1)
				close(started)
				select {
				case <-r.Context().Done():
				case <-time.After(time.Second):
				}
			}))
			defer srv.Close()
			signals := make(chan os.Signal, 1)
			go func() { <-started; signals <- sig }()
			var out, errout bytes.Buffer
			code := run([]string{"-workdir", dir, "-session", path}, strings.NewReader("/execute\n/mode\n/execute\n/exit\n"),
				&out, &errout, envFor(srv.URL), signals)
			if code != 0 || calls.Load() != 1 || !strings.Contains(errout.String(), "canceled") {
				t.Fatal(code, calls.Load(), errout.String())
			}
			s := openCLISession(t, dir, path)
			if s.LatestWorkflow().Phase != session.PhaseCanceled || len(s.Load()) != 3 {
				t.Fatal("approval ignored active signal context", s.LatestWorkflow())
			}
			if sig == os.Interrupt && !strings.Contains(out.String(), "phase=canceled") {
				t.Fatal("interrupt exited rather than returning to idle")
			}
		})
	}
}

func TestCLIHookErrorClassification(t *testing.T) {
	private := errors.New("PRIVATE callback body and event contents")
	for _, cause := range []error{private, errors.Join(private, context.Canceled), errors.Join(private, context.DeadlineExceeded)} {
		err := fmt.Errorf("wrapped: %w", errors.Join(agent.ErrHook, cause))
		if got := turnStopReason(err); got != "turn stopped hook failed" || strings.Contains(got, "PRIVATE") {
			t.Fatal("hook callback text leaked", got)
		}
		if got := compactionStopReason(err); got != "turn stopped hook failed" {
			t.Fatal("hook classification lost", got)
		}
	}
	if got := turnStopReason(errors.Join(agent.ErrHook, private, agent.ErrSessionPersistence)); got != "session persistence failed; exiting" {
		t.Fatal("disk failure must take precedence", got)
	}
}

func TestCLIPlanRejectsBusinessToolsWithYes(t *testing.T) {
	for _, name := range []string{"write", "edit", "bash"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				args := map[string]string{
					"write": `{"path":"file","content":"bad"}`,
					"edit":  `{"path":"file","old_text":"old","new_text":"bad"}`,
					"bash":  `{"command":"touch file"}`,
				}[name]
				sendTool(w, name, args)
			}))
			defer srv.Close()
			var out, errout bytes.Buffer
			code := run([]string{"-workdir", dir, "-prompt", "task", "-mode", "plan", "-yes"},
				strings.NewReader(""), &out, &errout, envFor(srv.URL), nil)
			if code != 1 || calls.Load() != 1 || strings.Contains(errout.String(), "Allow ") ||
				strings.Contains(errout.String(), "Plan awaiting approval") {
				t.Fatal("invalid planning response accepted", code, errout.String())
			}
			if _, err := os.Stat(filepath.Join(dir, "file")); !os.IsNotExist(err) {
				t.Fatal("business tool bypassed plan gate", err)
			}
			s := openCLISession(t, dir, "")
			if s.LatestWorkflow().Phase != session.PhaseFailed || len(s.Load()) != 2 || len(s.Pending()) != 0 {
				t.Fatal("invalid response created plan or tool messages", s.LatestWorkflow())
			}
		})
	}
}

func TestCLIRecoveredYesDoesNotApproveAndApprovalStillAuthorizes(t *testing.T) {
	for _, approve := range []bool{false, true} {
		dir := t.TempDir()
		path := seedAwaitingSession(t, dir)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req deepseek.Request
			json.NewDecoder(r.Body).Decode(&req)
			if calls.Add(1) == 1 {
				sendTool(w, "write", `{"path":"file","content":"ok"}`)
			} else {
				result := requestTool(req, "w")
				if result == nil || !strings.Contains(result.Content, "denied") {
					t.Error("plan approval bypassed ordinary authorization", result)
				}
				stop(w)
			}
		}))
		args, input := []string{"-workdir", dir, "-session", path}, "/mode\n/exit\n"
		if approve {
			input = "/execute\nn\n/exit\n"
		} else {
			args = append(args, "-yes", "-mode", "execute")
		}
		var out, errout bytes.Buffer
		code := run(args, strings.NewReader(input), &out, &errout, envFor(srv.URL), nil)
		srv.Close()
		wantCalls, phase := int32(0), session.PhaseAwaitingApproval
		if approve {
			wantCalls, phase = 2, session.PhaseFinished
		}
		if code != 0 || calls.Load() != wantCalls {
			t.Fatal(code, calls.Load(), errout.String())
		}
		if _, err := os.Stat(filepath.Join(dir, "file")); !os.IsNotExist(err) {
			t.Fatal("authorization bypassed", err)
		}
		s := openCLISession(t, dir, path)
		if s.LatestWorkflow().TaskID != 1 || s.LatestWorkflow().Mode != session.ModePlan || s.LatestWorkflow().Phase != phase {
			t.Fatal("recovered snapshot changed", s.LatestWorkflow())
		}
	}
}
