package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"pigo/internal/deepseek"
)

func TestActualSessionProtection(t *testing.T) {
	dir := t.TempDir()
	r, err := New(dir, 0, func(context.Context, deepseek.ToolCall) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	r.SetBusinessAllowed(true)
	path := filepath.Join(dir, "active.jsonl")
	content := []byte("session contents\n")
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, filepath.Join(dir, "hardlink.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(dir, "symlink.jsonl")); err != nil {
		t.Fatal(err)
	}
	// Exercise canonicalization of a session path whose parent is a symlink.
	if err := os.Symlink(dir, filepath.Join(dir, "parent")); err != nil {
		t.Fatal(err)
	}
	if err := r.ProtectSession(filepath.Join(dir, "parent", "active.jsonl")); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"active.jsonl", "hardlink.jsonl", "symlink.jsonl"} {
		for _, name := range []string{"write", "edit"} {
			t.Run(name+"/"+target, func(t *testing.T) {
				a := map[string]any{"path": target, "content": "overwritten"}
				if name == "edit" {
					a = map[string]any{"path": target, "old_text": "session", "new_text": "overwritten"}
				}
				if result := execute(r, call(name, a)); !strings.Contains(result, "session file is protected") {
					t.Fatal(result)
				}
				got, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(got, content) {
					t.Fatalf("session changed: %q, %v", got, err)
				}
			})
		}
	}
	if result := execute(r, call("read", map[string]any{"path": "active.jsonl"})); strings.Contains(result, `"error"`) {
		t.Fatal(result)
	}
	if result := execute(r, call("write", map[string]any{"path": "normal", "content": "normal"})); strings.Contains(result, `"error"`) {
		t.Fatal(result)
	}
}

func toolCall(name, raw string) deepseek.ToolCall {
	return deepseek.ToolCall{ID: "test", Type: "function", Function: deepseek.FunctionCall{Name: name, Arguments: raw}}
}
func call(name string, a any) deepCall {
	b, _ := json.Marshal(a)
	return deepCall{name, string(b)}
}

type deepCall struct{ name, raw string }

func execute(r *Registry, c deepCall) string {
	return r.Execute(context.Background(), toolCall(c.name, c.raw))
}

func TestBusinessGate(t *testing.T) {
	for _, tc := range []struct {
		name, raw, target, want string
	}{
		{"write", `{"path":"sub/written","content":"new"}`, "sub/written", "new"},
		{"edit", `{"path":"existing","old_text":"old","new_text":"new"}`, "existing", "new"},
		{"bash", `{"command":"printf new > marker"}`, "marker", "new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			authCalls := 0
			r, err := New(dir, 0, func(context.Context, deepseek.ToolCall) bool {
				authCalls++
				return true // Equivalent to the CLI's -yes authorization.
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "existing"), []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
			c := toolCall(tc.name, tc.raw)
			assertLocked := func() {
				t.Helper()
				before := authCalls
				if err := r.Validate(c); !errors.Is(err, ErrBusinessLocked) {
					t.Fatalf("Validate: %v", err)
				}
				var result map[string]string
				if s := r.Execute(context.Background(), c); json.Unmarshal([]byte(s), &result) != nil || result["error"] != ErrBusinessLocked.Error() {
					t.Fatalf("Execute: %s", s)
				}
				if authCalls != before {
					t.Fatal("locked execution called Authorize")
				}
			}
			assertUnchanged := func() {
				t.Helper()
				b, err := os.ReadFile(filepath.Join(dir, "existing"))
				if err != nil || string(b) != "old" {
					t.Fatalf("edit side effect: %q, %v", b, err)
				}
				for _, path := range []string{"sub", "marker"} {
					if _, err := os.Stat(filepath.Join(dir, path)); !os.IsNotExist(err) {
						t.Fatalf("unexpected side effect at %s: %v", path, err)
					}
				}
			}
			assertLocked()
			assertUnchanged()
			read := toolCall("read", `{"path":"existing"}`)
			if err := r.Validate(read); err != nil {
				t.Fatal(err)
			}
			if s := r.Execute(context.Background(), read); !strings.Contains(s, `"content":"old"`) || authCalls != 0 {
				t.Fatalf("locked read: %s, authorizations: %d", s, authCalls)
			}

			r.SetBusinessAllowed(true)
			if err := r.Validate(c); err != nil {
				t.Fatal(err)
			}
			// A successful preflight must not bypass a subsequently closed gate.
			r.SetBusinessAllowed(false)
			assertLocked()
			assertUnchanged()
			r.SetBusinessAllowed(true)
			for _, auth := range []Authorize{nil, func(context.Context, deepseek.ToolCall) bool {
				authCalls++
				return false
			}} {
				r.Authorize = auth
				if s := r.Execute(context.Background(), c); s != ErrorResult(errors.New("permission denied")) {
					t.Fatal(s)
				}
				assertUnchanged()
			}
			r.Authorize = func(context.Context, deepseek.ToolCall) bool {
				authCalls++
				return true
			}
			before := authCalls
			if s := r.Execute(context.Background(), c); strings.Contains(s, `"error"`) || authCalls != before+1 {
				t.Fatalf("allowed execution: %s, authorizations: %d", s, authCalls)
			}
			b, err := os.ReadFile(filepath.Join(dir, tc.target))
			if err != nil || string(b) != tc.want {
				t.Fatalf("allowed side effect: %q, %v", b, err)
			}
			r.SetBusinessAllowed(false)
			assertLocked()
		})
	}
}

func TestRegistryToolSet(t *testing.T) {
	defs := Definitions()
	want := []string{"read", "write", "edit", "bash"}
	if len(defs) != len(want) {
		t.Fatalf("definitions: %+v", defs)
	}
	for i, name := range want {
		if defs[i].Function.Name != name {
			t.Fatalf("definition %d: %+v", i, defs[i])
		}
	}
	r, err := New(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, allowed := range []bool{false, true} {
		r.SetBusinessAllowed(allowed)
		c := toolCall("propose_plan", `{"plan":"not a Registry tool"}`)
		if err := r.Validate(c); err == nil || err.Error() != "unknown tool" {
			t.Fatalf("Validate: %v", err)
		}
		if s := r.Execute(context.Background(), c); s != ErrorResult(errors.New("unknown tool")) {
			t.Fatal(s)
		}
		// Argument errors remain checked before workflow permission.
		c = toolCall("write", `{"path":"x"}`)
		if err := r.Validate(c); err == nil || err.Error() != "missing field content" {
			t.Fatalf("Validate: %v", err)
		}
		if s := r.Execute(context.Background(), c); s != ErrorResult(errors.New("missing field content")) {
			t.Fatal(s)
		}
	}
}

func TestBuiltinAuthorizationRevokesBusinessGate(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"write", `{"path":"side-effect","content":"after"}`},
		{"edit", `{"path":"side-effect","old_text":"before","new_text":"after"}`},
		{"bash", `{"command":"printf after > side-effect"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "side-effect")
			if err := os.WriteFile(path, []byte("before"), 0600); err != nil {
				t.Fatal(err)
			}
			r, err := New(dir, 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			r.SetBusinessAllowed(true)
			authorizations := 0
			r.Authorize = func(context.Context, deepseek.ToolCall) bool {
				authorizations++
				r.SetBusinessAllowed(false)
				return true
			}
			if result := r.Execute(context.Background(), toolCall(tc.name, tc.raw)); result != ErrorResult(ErrBusinessLocked) || authorizations != 1 {
				t.Fatalf("revoked execution: %s, authorizations=%d", result, authorizations)
			}
			content, err := os.ReadFile(path)
			if err != nil || string(content) != "before" {
				t.Fatalf("side effect after revocation: %q, %v", content, err)
			}
			if result := execute(r, call("read", map[string]any{"path": "side-effect"})); !strings.Contains(result, `"content":"before"`) || authorizations != 1 {
				t.Fatalf("locked read changed: %s, authorizations=%d", result, authorizations)
			}
		})
	}
}

func TestFiles(t *testing.T) {
	dir := t.TempDir()
	r, _ := New(dir, 0, func(context.Context, deepseek.ToolCall) bool { return true })
	r.SetBusinessAllowed(true)
	if s := execute(r, call("write", map[string]any{"path": "sub/f", "content": "one\ntwo\nthree\n"})); strings.Contains(s, "error") {
		t.Fatal(s)
	}
	s := execute(r, call("read", map[string]any{"path": "sub/f", "offset": 2, "limit": 1}))
	if !strings.Contains(s, `two\n`) || !strings.Contains(s, `"truncated":true`) {
		t.Fatal(s)
	}
	p := filepath.Join(dir, "sub/f")
	os.Chmod(p, 0755)
	if s = execute(r, call("edit", map[string]any{"path": "sub/f", "old_text": "two", "new_text": "new"})); strings.Contains(s, "error") {
		t.Fatal(s)
	}
	st, _ := os.Stat(p)
	if st.Mode().Perm() != 0755 {
		t.Fatal(st.Mode())
	}
	for _, c := range []deepCall{
		call("edit", map[string]any{"path": "sub/f", "old_text": "", "new_text": "x"}),
		call("read", map[string]any{"path": "sub/f", "other": 1}),
		call("read", map[string]any{"path": "sub/f", "offset": 0}),
		call("read", map[string]any{"path": "sub/f", "offset": "1"}),
		call("read", map[string]any{"path": nil}),
		call("write", map[string]any{"path": ".pigo/sessions/a", "content": "x"}),
		call("write", map[string]any{"path": "../escape", "content": "x"}),
		call("write", map[string]any{"path": "big", "content": strings.Repeat("x", MaxFile+1)}),
		call("read", map[string]any{"path": "sub"}),
		call("nope", map[string]any{}),
	} {
		if s := execute(r, c); !strings.Contains(s, "error") {
			t.Fatal(c, s)
		}
	}
	r.Authorize = nil
	if s := execute(r, call("write", map[string]any{"path": "x", "content": "x"})); !strings.Contains(s, "permission denied") {
		t.Fatal(s)
	}
}
func TestBoundary(t *testing.T) {
	dir, out := t.TempDir(), t.TempDir()
	r, _ := New(dir, 0, func(context.Context, deepseek.ToolCall) bool { return true })
	r.SetBusinessAllowed(true)
	os.WriteFile(filepath.Join(out, "secret"), []byte("secret"), 0600)
	os.Symlink(out, filepath.Join(dir, "link"))
	for _, name := range []string{"read", "write", "edit"} {
		c := call(name, map[string]any{"path": "link/secret"})
		switch name {
		case "write":
			c = call(name, map[string]any{"path": "link/new/child", "content": "x"})
		case "edit":
			c = call(name, map[string]any{"path": "link/secret", "old_text": "secret", "new_text": "x"})
		}
		if s := execute(r, c); !strings.Contains(s, "error") {
			t.Fatal(s)
		}
	}
	os.MkdirAll(filepath.Join(dir, ".pigo"), 0700)
	os.Symlink(filepath.Join(dir, ".pigo"), filepath.Join(dir, "alias"))
	if s := execute(r, call("write", map[string]any{"path": "alias/x", "content": "x"})); !strings.Contains(s, "error") {
		t.Fatal(s)
	}
	os.WriteFile(filepath.Join(dir, "binary"), []byte{0, 1}, 0600)
	syscall.Mkfifo(filepath.Join(dir, "fifo"), 0600)
	for _, p := range []string{"binary", "fifo"} {
		if s := execute(r, call("read", map[string]any{"path": p})); !strings.Contains(s, "error") {
			t.Fatal(s)
		}
	}
	os.WriteFile(filepath.Join(dir, "large"), []byte(strings.Repeat("x", MaxOutput+100)), 0600)
	if s := execute(r, call("read", map[string]any{"path": "large"})); !strings.Contains(s, `"truncated":true`) {
		t.Fatal(s)
	}
	os.WriteFile(filepath.Join(dir, "duplicate"), []byte("xx"), 0600)
	if s := execute(r, call("edit", map[string]any{"path": "duplicate", "old_text": "x", "new_text": "y"})); !strings.Contains(s, "error") {
		t.Fatal(s)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "duplicate"))
	if string(b) != "xx" {
		t.Fatal(string(b))
	}
	os.WriteFile(filepath.Join(dir, "huge"), []byte(strings.Repeat("x", MaxFile+1)), 0600)
	if s := execute(r, call("edit", map[string]any{"path": "huge", "old_text": "x", "new_text": "y"})); !strings.Contains(s, "error") {
		t.Fatal(s)
	}
}
