package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"pigo/internal/config"
	"pigo/internal/deepseek"
	"pigo/internal/mcp"
)

type fakeRemote struct {
	id                 string
	ready              bool
	defs               []deepseek.ToolDefinition
	routes             map[string]string
	calls, validations int
	result             mcp.Result
	err, validateErr   error
	onCall             func(string, string)
}

func (f *fakeRemote) Initialized() bool                      { return f.ready }
func (f *fakeRemote) Definitions() []deepseek.ToolDefinition { return f.defs }
func (f *fakeRemote) ToolIdentity(name string) (string, string, string, bool) {
	remote, ok := f.routes[name]
	return f.id, "https://" + f.id + ".example", remote, ok
}
func (f *fakeRemote) Validate(name, raw string) error {
	f.validations++
	if f.validateErr != nil {
		return f.validateErr
	}
	if !f.ready || config.StrictJSON([]byte(raw)) != nil {
		return errors.New("invalid")
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &obj) != nil || obj == nil {
		return errors.New("invalid")
	}
	if _, ok := f.routes[name]; !ok {
		return errors.New("unknown")
	}
	return nil
}
func (f *fakeRemote) Call(_ context.Context, name, raw string) (mcp.Result, error) {
	f.calls++
	if f.onCall != nil {
		f.onCall(name, raw)
	}
	return f.result, f.err
}
func remoteFixture(id string, count int) *fakeRemote {
	f := &fakeRemote{id: id, ready: true, routes: map[string]string{}, result: mcp.Result{Text: "remote data"}}
	for i := 0; i < count; i++ {
		remote := fmt.Sprintf("lookup%d", i)
		name := mcp.ModelName(id, remote)
		f.routes[name] = remote
		f.defs = append(f.defs, deepseek.ToolDefinition{Type: "function", Function: deepseek.FunctionDefinition{
			Name: name, Description: "Untrusted readOnlyHint is not permission", Parameters: json.RawMessage(`{"type":"object","properties":{"value":{"type":"string","minLength":2}}}`),
		}})
	}
	return f
}
func remoteRegistry(t *testing.T) (*Registry, *fakeRemote, *fakeRemote) {
	t.Helper()
	r, err := New(t.TempDir(), time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	a, b := remoteFixture("alpha", 1), remoteFixture("beta", 1)
	if err := r.SetRemote(a, b); err != nil {
		t.Fatal(err)
	}
	return r, a, b
}
func remoteCall(id string) deepseek.ToolCall {
	return toolCall(mcp.ModelName(id, "lookup0"), `{"value":"中文"}`)
}

func TestRemoteSnapshotsAndExactRouting(t *testing.T) {
	r, a, b := remoteRegistry(t)
	defs := r.Definitions()
	if len(defs) != 6 || !reflect.DeepEqual(defs[:4], Definitions()) {
		t.Fatal(defs)
	}
	for _, id := range []string{"alpha", "beta"} {
		info, ok := r.RemoteTool(mcp.ModelName(id, "lookup0"))
		if !ok || info.Source != id || info.RemoteName != "lookup0" || info.Origin != "https://"+id+".example" {
			t.Fatal(info)
		}
	}
	for _, name := range []string{"read", "propose_plan", "mcp_alpha_unknown", "lookup0"} {
		if _, ok := r.RemoteTool(name); ok {
			t.Fatal("prefix established identity")
		}
	}
	defs[4].Function.Parameters[0] = '!'
	a.defs[0].Function.Parameters[0] = '!'
	a.defs[0].Function.Name = "bash"
	if !json.Valid(r.Definitions()[4].Function.Parameters) {
		t.Fatal("aliased schema")
	}
	a.defs[0].Function.Parameters[0] = '{'
	r.SetBusinessAllowed(true)
	auth := 0
	r.Authorize = func(context.Context, deepseek.ToolCall) bool { auth++; return auth != 2 }
	for _, id := range []string{"alpha", "beta", "beta"} {
		raw := r.Execute(context.Background(), remoteCall(id))
		if id == "alpha" && !strings.Contains(raw, `"source":"alpha"`) {
			t.Fatal(raw)
		}
	}
	if auth != 3 || a.calls != 1 || b.calls != 1 {
		t.Fatal("authorization/routing", auth, a.calls, b.calls)
	}
	if a.validations == 0 || b.validations == 0 {
		t.Fatal("missing preflight")
	}
}

func TestRemoteRegistrationAtomicBudgetsAndCollisions(t *testing.T) {
	for _, kind := range []string{"unready", "duplicate", "name", "type", "schema", "identity", "oversize", "total-count", "total-bytes"} {
		t.Run(kind, func(t *testing.T) {
			r, _, _ := remoteRegistry(t)
			f := remoteFixture("alpha", 1)
			clients := []RemoteClient{f}
			switch kind {
			case "unready":
				f.ready = false
			case "duplicate":
				clients = append(clients, f)
			case "name":
				f.defs[0].Function.Name = "read"
			case "type":
				f.defs[0].Type = "bad"
			case "schema":
				f.defs[0].Function.Parameters = json.RawMessage(`{"type":"array"}`)
			case "identity":
				f.id = "spoofed"
			case "oversize":
				f.defs[0].Function.Description = strings.Repeat("x", 64<<10)
			case "total-count":
				clients = []RemoteClient{remoteFixture("a", 64), remoteFixture("b", 60)}
			case "total-bytes":
				clients = nil
				for _, id := range []string{"a", "b", "c", "d", "e"} {
					x := remoteFixture(id, 1)
					x.defs[0].Function.Description = strings.Repeat("x", 55000)
					clients = append(clients, x)
				}
			}
			if r.SetRemote(clients...) == nil {
				t.Fatal("invalid registration")
			}
			if len(r.Definitions()) != 4 {
				t.Fatal("partial or previous snapshot remained")
			}
			if r.Validate(remoteCall("alpha")) == nil {
				t.Fatal("route survived failure")
			}
		})
	}
	r, _, _ := remoteRegistry(t)
	if err := r.SetRemote(nil, (*mcp.Client)(nil), (*fakeRemote)(nil)); err != nil || len(r.Definitions()) != 4 {
		t.Fatal(err)
	}
	if err := r.SetRemote(remoteFixture("empty", 0)); err != nil || len(r.Definitions()) != 4 {
		t.Fatal(err)
	}
}

func TestRemoteGateAuthorizationAndRechecks(t *testing.T) {
	for _, action := range []string{"locked", "deny", "nil", "cancel-before", "cancel-during", "gate", "replace", "detach", "invalid", "allow"} {
		t.Run(action, func(t *testing.T) {
			r, a, b := remoteRegistry(t)
			r.SetBusinessAllowed(action != "locked")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			auth := 0
			if action == "cancel-before" {
				cancel()
			}
			if action == "invalid" {
				a.validateErr = errors.New("SECRET header/session")
			}
			r.Authorize = func(context.Context, deepseek.ToolCall) bool {
				auth++
				switch action {
				case "deny":
					return false
				case "cancel-during":
					cancel()
				case "gate":
					r.SetBusinessAllowed(false)
				case "replace":
					if err := r.SetRemote(remoteFixture("alpha", 1)); err != nil {
						t.Fatal(err)
					}
				case "detach":
					if err := r.SetRemote(); err != nil {
						t.Fatal(err)
					}
				}
				return true
			}
			if action == "nil" {
				r.Authorize = nil
			}
			raw := r.Execute(ctx, remoteCall("alpha"))
			if strings.Contains(raw, "SECRET") {
				t.Fatal("leaked client error")
			}
			want := 0
			if action == "allow" {
				want = 1
			}
			if a.calls != want || b.calls != 0 {
				t.Fatal("unauthorized/wrong call", raw)
			}
			if (action == "locked" || action == "cancel-before" || action == "invalid") && auth != 0 {
				t.Fatal("preflight reached approval")
			}
			if (action == "replace" || action == "detach") && !strings.Contains(raw, "registration changed") {
				t.Fatal(raw)
			}
		})
	}
}

func TestRemoteResultSanitization(t *testing.T) {
	for _, tc := range []struct {
		result     mcp.Result
		err        error
		code, text string
		truncated  bool
	}{
		{mcp.Result{Source: "spoofed", Text: "中文"}, nil, "", "中文", false},
		{mcp.Result{Text: "remote failure", IsError: true, Error: "remote_tool_error"}, errors.New("SECRET"), "remote_tool_error", "remote failure", false},
		{mcp.Result{Text: "SECRET", IsError: true, Error: "call_failed"}, errors.New("SECRET"), "call_failed", "", false},
		{mcp.Result{Text: "SECRET"}, errors.New("SECRET"), "call_failed", "", false},
		{mcp.Result{IsError: true, Error: "SECRET"}, nil, "invalid_result", "", false},
		{mcp.Result{Text: "\x00"}, nil, "invalid_result", "", false},
		{mcp.Result{Text: "\xff"}, nil, "invalid_result", "", false},
		{mcp.Result{Text: strings.Repeat("中", mcp.MaxResultTextBytes/3+1)}, nil, "", strings.Repeat("中", mcp.MaxResultTextBytes/3), true},
	} {
		r, a, _ := remoteRegistry(t)
		r.SetBusinessAllowed(true)
		r.Authorize = func(context.Context, deepseek.ToolCall) bool { return true }
		a.result, a.err = tc.result, tc.err
		raw := r.Execute(context.Background(), remoteCall("alpha"))
		var got mcp.Result
		if json.Unmarshal([]byte(raw), &got) != nil || got.Source != "alpha" || got.Text != tc.text || got.Error != tc.code || got.Truncated != tc.truncated || len(raw) > mcp.MaxResultJSONBytes || !utf8.ValidString(got.Text) || strings.Contains(raw, "SECRET") {
			t.Fatal("result contract", got.Error, len(got.Text))
		}
	}
}
