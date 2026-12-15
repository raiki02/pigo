package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pigo/internal/config"
	"pigo/internal/deepseek"
	"pigo/internal/mcp"
)

func permissionRegistry(t *testing.T, mode string, rules ...config.PermissionRule) *Registry {
	t.Helper()
	r, err := New(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ConfigurePermissions(config.Permissions{Mode: mode, Rules: rules}, nil); err != nil {
		t.Fatal(err)
	}
	r.SetBusinessAllowed(true)
	return r
}
func toolCall(name, raw string) deepseek.ToolCall {
	return deepseek.ToolCall{ID: "test", Type: "function", Function: deepseek.FunctionCall{Name: name, Arguments: raw}}
}
func requireDenied(t *testing.T, raw string) {
	t.Helper()
	var result struct {
		Code     string
		Executed *bool
		Hint     string
	}
	if json.Unmarshal([]byte(raw), &result) != nil || result.Code != "denied" || result.Executed == nil || *result.Executed || result.Hint == "" {
		t.Fatal(raw)
	}
}

func TestPermissionPriority(t *testing.T) {
	r := permissionRegistry(t, "bypassPermissions", config.PermissionRule{Action: "allow", Tool: "write"}, config.PermissionRule{Action: "ask", Tool: "write", Pattern: "src/**"}, config.PermissionRule{Action: "deny", Tool: "write", Pattern: "src/locked.go"})
	var prompts []string
	r.confirm = func(_ context.Context, q PermissionRequest) bool {
		if q.CanRemember {
			t.Fatal("forced ask was reusable")
		}
		prompts = append(prompts, q.Reason)
		return false
	}
	for _, name := range []string{"src/locked.go", "src/nested/a.go", ".git/config", "private/.env.local"} {
		requireDenied(t, r.Execute(t.Context(), toolCall("write", `{"path":"`+name+`","content":"x"}`)))
		if _, err := os.Stat(filepath.Join(r.Workdir, name)); !os.IsNotExist(err) {
			t.Fatal(name, err)
		}
	}
	if strings.Join(prompts, ",") != "explicit ask rule,sensitive file,sensitive file" {
		t.Fatal(prompts)
	}
	if got := r.Execute(t.Context(), toolCall("write", `{"path":"public","content":"x"}`)); Inspect(got).Failed() {
		t.Fatal(got)
	}
}

func TestDontAskAndExactCommands(t *testing.T) {
	r := permissionRegistry(t, "dontAsk", config.PermissionRule{Action: "allow", Tool: "bash", Pattern: "go test ./..."}, config.PermissionRule{Action: "ask", Tool: "read"})
	r.confirm = func(context.Context, PermissionRequest) bool { t.Fatal("dontAsk prompted"); return true }
	requireDenied(t, r.Execute(t.Context(), toolCall("read", `{"path":"a"}`)))
	requireDenied(t, r.Execute(t.Context(), toolCall("write", `{"path":"a","content":"x"}`)))
	for _, command := range []string{"go test ./...", "go test ./... && echo other", "go test ./...\nother"} {
		action, _ := r.decision(permissionTarget{tool: "bash", value: command})
		if (action == "allow") != (command == "go test ./...") {
			t.Fatal(command, action)
		}
	}
}

func TestPermissionPathsAndChildren(t *testing.T) {
	r := permissionRegistry(t, "dontAsk", config.PermissionRule{Action: "deny", Tool: "read", Pattern: "private/**"}, config.PermissionRule{Action: "allow", Tool: "write", Pattern: "public/**"})
	for _, dir := range []string{"public", "private"} {
		if err := os.Mkdir(filepath.Join(r.Workdir, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../private", filepath.Join(r.Workdir, "public/link")); err != nil {
		t.Fatal(err)
	}
	child, err := r.SubRegistry([]string{"read", "write"})
	if err != nil {
		t.Fatal(err)
	}
	child.SetBusinessAllowed(true)
	if child.ConfigurePermissions(config.Permissions{Mode: "bypassPermissions"}, nil) == nil {
		t.Fatal("child replaced policy")
	}
	for _, reg := range []*Registry{r, child} {
		requireDenied(t, reg.Execute(t.Context(), toolCall("read", `{"path":"public/link/file"}`)))
		requireDenied(t, reg.Execute(t.Context(), toolCall("write", `{"path":"public/link/file","content":"x"}`)))
		if got := reg.Execute(t.Context(), toolCall("write", `{"path":"public/ok","content":"x"}`)); Inspect(got).Failed() {
			t.Fatal(got)
		}
	}
}

func TestChildCannotReuseMainFileGrant(t *testing.T) {
	r := permissionRegistry(t, "default")
	r.confirm = func(_ context.Context, q PermissionRequest) bool {
		return q.CanRemember && q.Target == "out"
	}
	child, err := r.SubRegistry([]string{"write"})
	if err != nil {
		t.Fatal(err)
	}
	child.SetBusinessAllowed(true)
	call := toolCall("write", `{"path":"out","content":"main"}`)
	if got := r.Execute(t.Context(), call); Inspect(got).Failed() {
		t.Fatal(got)
	}
	requireDenied(t, child.Execute(t.Context(), call))
}

func TestApprovalCannotMigrateToAnotherPath(t *testing.T) {
	r := permissionRegistry(t, "default")
	for _, dir := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(r.Workdir, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(r.Workdir, "link")
	if err := os.Symlink("a", link); err != nil {
		t.Fatal(err)
	}
	r.confirm = func(_ context.Context, q PermissionRequest) bool {
		if q.Target != "a/file" || q.CanRemember {
			t.Fatal(q)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("b", link); err != nil {
			t.Fatal(err)
		}
		return true
	}
	got := r.Execute(t.Context(), toolCall("write", `{"path":"link/file","content":"x"}`))
	if !Inspect(got).Failed() {
		t.Fatal(got)
	}
	if _, err := os.Stat(filepath.Join(r.Workdir, "b/file")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestPlanRechecksPermission(t *testing.T) {
	r := permissionRegistry(t, "acceptEdits", config.PermissionRule{Action: "deny", Tool: "write", Pattern: "blocked"}, config.PermissionRule{Action: "ask", Tool: "write", Pattern: "pending"})
	n := 0
	r.confirm = func(context.Context, PermissionRequest) bool { n++; return false }
	r.SetPlanningAllowed(true)
	requireDenied(t, r.Execute(t.Context(), toolCall("write", `{"path":"blocked","content":"x"}`)))
	got := r.Execute(t.Context(), toolCall("write", `{"path":"pending","content":"x"}`))
	if n != 0 || len(r.PendingOperations()) != 1 || !strings.Contains(got, "captured") {
		t.Fatal(n, got)
	}
	if got := r.Execute(t.Context(), toolCall("bash", `{"command":"echo test"}`)); Inspect(got).Status != "denied" {
		t.Fatal(got)
	}
	r.SetBusinessAllowed(true)
	if err := r.ApplyPendingOperations(t.Context()); err == nil || n != 1 {
		t.Fatal(err, n)
	}
	if _, err := os.Stat(filepath.Join(r.Workdir, "pending")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if got := r.Execute(t.Context(), toolCall("write", `{"path":"other","content":"x"}`)); Inspect(got).Failed() || n != 1 {
		t.Fatal(got, n)
	}
}

func TestMCPPermissionsInPlan(t *testing.T) {
	r := permissionRegistry(t, "default", config.PermissionRule{Action: "deny", Tool: "mcp", Pattern: "demo/search"}, config.PermissionRule{Action: "allow", Tool: "mcp", Pattern: "demo/*"})
	r.SetPlanningAllowed(true)
	f := &failedRemote{}
	r.remoteTools = map[string]remoteRoute{}
	for _, name := range []string{"search", "list"} {
		id := mcp.ModelName("demo", name)
		r.remoteTools[id] = remoteRoute{client: f, info: RemoteToolInfo{Source: "demo", RemoteName: name}, capability: mcp.ToolCapabilitySnapshot{Capability: mcp.CapabilityRead}}
		got := r.Execute(t.Context(), toolCall(id, `{}`))
		if name == "search" {
			requireDenied(t, got)
			if f.calls != 0 {
				t.Fatal(f.calls)
			}
		} else if f.calls != 1 {
			t.Fatal(got)
		}
	}
	r.permissions.Rules = nil
	requireDenied(t, r.Execute(t.Context(), toolCall(mcp.ModelName("demo", "list"), `{}`)))
	if f.calls != 1 {
		t.Fatal("unconfirmed remote read")
	}
}

type permissionDispatcher struct{ invoked bool }

func (*permissionDispatcher) Validate(string) error { return nil }
func (d *permissionDispatcher) Dispatch(context.Context, string) string {
	d.invoked = true
	return `{}`
}

func TestPermissionBeforeDelegation(t *testing.T) {
	r := permissionRegistry(t, "bypassPermissions", config.PermissionRule{Action: "deny", Tool: "dispatch_subagents"})
	d := &permissionDispatcher{}
	if err := r.SetDispatch(d); err != nil {
		t.Fatal(err)
	}
	call := toolCall("dispatch_subagents", `{"task":"review","agents":[{"name":"one","role":"explore","prompt":"read"}]}`)
	requireDenied(t, r.Execute(t.Context(), call))
	if d.invoked {
		t.Fatal("delegation started before approval")
	}
}

func TestProtectedPermissionFiles(t *testing.T) {
	r := permissionRegistry(t, "bypassPermissions")
	file := filepath.Join(r.Workdir, "rules.json")
	if err := os.WriteFile(file, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	mcpFile := filepath.Join(r.Workdir, "custom.json")
	if err := os.WriteFile(mcpFile, []byte(`{"mcpServers":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]string{"-workdir", r.Workdir, "-permissions", file, "-mcp-config", mcpFile, "-yes"}, func(k string) string {
		if k == "DEEPSEEK_API_KEY" {
			return "fake"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	var prompts int
	if err := r.ConfigurePermissions(cfg.Permissions, func(_ context.Context, q PermissionRequest) bool {
		prompts++
		if q.Reason != "sensitive file" || q.CanRemember {
			t.Fatal(q)
		}
		return false
	}); err != nil {
		t.Fatal(err)
	}
	for source, alias := range map[string]string{file: "linked", mcpFile: "linked-mcp"} {
		if err := os.Link(source, filepath.Join(r.Workdir, alias)); err != nil {
			t.Fatal(err)
		}
	}
	requireDenied(t, r.Execute(t.Context(), toolCall("read", `{"path":"rules.json"}`)))
	requireDenied(t, r.Execute(t.Context(), toolCall("write", `{"path":"linked","content":"changed"}`)))
	if b, err := os.ReadFile(file); err != nil || string(b) != "{}" || prompts != 0 {
		t.Fatal(err, prompts)
	}
	for _, path := range []string{"custom.json", "linked-mcp"} {
		requireDenied(t, r.Execute(t.Context(), toolCall("read", `{"path":"`+path+`"}`)))
	}
	if prompts != 2 {
		t.Fatal(prompts)
	}
}
