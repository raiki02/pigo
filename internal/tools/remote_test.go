package tools

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"pigo/internal/deepseek"
	"pigo/internal/mcp"
)

// This fake implements only the fixed DeepWiki contract. It has no HTTP client
// or endpoint; Call counts stand in for tools/call network requests.
type fakeDeepWiki struct {
	ready       bool
	defs        []deepseek.ToolDefinition
	validations int
	calls       int
	validateErr error
	result      mcp.Result
	callErr     error
	onCall      func(context.Context, string, string)
}

func (f *fakeDeepWiki) Initialized() bool                      { return f.ready }
func (f *fakeDeepWiki) Definitions() []deepseek.ToolDefinition { return f.defs }
func (f *fakeDeepWiki) Validate(name, raw string) error {
	f.validations++
	if f.validateErr != nil {
		return f.validateErr
	}
	if !f.ready {
		return errors.New("unavailable")
	}
	var args map[string]string
	if json.Unmarshal([]byte(raw), &args) != nil || args["repoName"] != "owner/repo" {
		return errors.New("invalid repoName")
	}
	if name == "deepwiki_ask_wiki_question" && args["question"] == "" {
		return errors.New("invalid question")
	}
	return nil
}
func (f *fakeDeepWiki) Call(ctx context.Context, name, raw string) (mcp.Result, error) {
	f.calls++
	if f.onCall != nil {
		f.onCall(ctx, name, raw)
	}
	return f.result, f.callErr
}

func deepWikiFixture() *fakeDeepWiki {
	f := &fakeDeepWiki{ready: true, result: mcp.Result{Text: "wiki text"}}
	for _, name := range []string{
		"deepwiki_read_wiki_structure", "deepwiki_read_wiki_contents", "deepwiki_ask_wiki_question",
	} {
		schema := `{"type":"object","properties":{"repoName":{"type":"string"}},"required":["repoName"],"additionalProperties":false}`
		if name == "deepwiki_ask_wiki_question" {
			schema = `{"type":"object","properties":{"repoName":{"type":"string"},"question":{"type":"string"}},"required":["repoName","question"],"additionalProperties":false}`
		}
		f.defs = append(f.defs, deepseek.ToolDefinition{Type: "function", Function: deepseek.FunctionDefinition{
			Name: name, Description: "Public DeepWiki data; requires authorization",
			Parameters: json.RawMessage(schema),
		}})
	}
	return f
}

func remoteRegistry(t *testing.T) (*Registry, *fakeDeepWiki) {
	t.Helper()
	r, err := New(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := deepWikiFixture()
	if err := r.SetDeepWiki(f); err != nil {
		t.Fatal(err)
	}
	return r, f
}

func remoteCall(name string) deepseek.ToolCall {
	raw := `{"repoName":"owner/repo"}`
	if name == "deepwiki_ask_wiki_question" {
		raw = `{"repoName":"owner/repo","question":"How does it work?\n中文"}`
	}
	return toolCall(name, raw)
}

func TestRemoteSnapshotAndIdentity(t *testing.T) {
	r, f := remoteRegistry(t)
	builtins := Definitions()
	defs := r.Definitions()
	if len(defs) != 7 || !reflect.DeepEqual(defs[:4], builtins) {
		t.Fatalf("definitions: %#v", defs)
	}
	for i, name := range []string{
		"deepwiki_ask_wiki_question", "deepwiki_read_wiki_contents", "deepwiki_read_wiki_structure",
	} {
		if defs[i+4].Function.Name != name {
			t.Fatal("unstable definition ordering")
		}
		info, ok := r.RemoteTool(name)
		if !ok || info.Source != "DeepWiki" || info.RemoteName != strings.TrimPrefix(name, "deepwiki_") {
			t.Fatalf("identity: %+v, %v", info, ok)
		}
		info.Source = "modified"
		if again, _ := r.RemoteTool(name); again.Source != "DeepWiki" {
			t.Fatal("identity was aliased")
		}
	}
	// Neither the client's storage nor a caller's returned definitions can
	// modify Registry's frozen snapshot (including RawMessage backing arrays).
	f.defs[0].Function.Parameters[0] = '!'
	f.defs[1].Function.Name = "bash"
	f.defs[2].Function.Description = "changed"
	defs[0].Function.Parameters[0] = '!'
	defs[4].Function.Parameters[0] = '!'
	defs[5].Function.Name = "read"
	defs[6].Function.Description = "changed"
	next := r.Definitions()
	if !reflect.DeepEqual(next[:4], builtins) || !json.Valid(next[4].Function.Parameters) ||
		next[5].Function.Name != "deepwiki_read_wiki_contents" ||
		next[6].Function.Description == "changed" || !reflect.DeepEqual(Definitions(), builtins) {
		t.Fatal("definitions were not deep-copied/frozen")
	}
	if f.calls != 0 || f.validations != 0 {
		t.Fatal("registration/definitions performed a call or validation")
	}
	for _, name := range []string{"read", "write", "edit", "bash", "propose_plan",
		"deepwiki_unknown", "deepwiki_ask_question", "ask_wiki_question", "deepwiki_read_wiki_structure_extra"} {
		if _, ok := r.RemoteTool(name); ok {
			t.Fatalf("unregistered identity: %s", name)
		}
	}
}

func TestRemoteRegistrationFailClosed(t *testing.T) {
	for _, mutation := range []string{"unready", "missing", "duplicate", "unknown", "read", "write", "edit",
		"bash", "propose_plan", "bad-type", "bad-schema", "oversize"} {
		t.Run(mutation, func(t *testing.T) {
			r, _ := remoteRegistry(t)
			f := deepWikiFixture()
			switch mutation {
			case "unready":
				f.ready = false
			case "missing":
				f.defs = f.defs[:2]
			case "duplicate":
				f.defs[1] = f.defs[0]
			case "bad-type":
				f.defs[0].Type = "other"
			case "bad-schema":
				f.defs[0].Function.Parameters = json.RawMessage(`{`)
			case "oversize":
				f.defs[0].Function.Description = strings.Repeat("x", 64<<10)
			default:
				f.defs[0].Function.Name = mutation
			}
			if err := r.SetDeepWiki(f); err == nil {
				t.Fatal("accepted invalid registration")
			}
			if !reflect.DeepEqual(r.Definitions(), Definitions()) {
				t.Fatal("failed registration retained remote definitions")
			}
			if _, ok := r.RemoteTool("deepwiki_read_wiki_structure"); ok {
				t.Fatal("failed registration retained identity")
			}
			if err := r.Validate(remoteCall("deepwiki_read_wiki_structure")); err == nil || err.Error() != "unknown tool" {
				t.Fatalf("failed registration still validates: %v", err)
			}
			if f.calls != 0 {
				t.Fatal("registration called remote")
			}
		})
	}
	r, _ := remoteRegistry(t)
	// The actual uninitialized client can be checked without contacting service.
	if err := r.SetDeepWiki(mcp.NewDeepWiki(time.Second)); err == nil || len(r.Definitions()) != 4 {
		t.Fatal("uninitialized actual client registered")
	}
	for _, client := range []DeepWikiClient{nil, (*mcp.Client)(nil), (*fakeDeepWiki)(nil)} {
		if err := r.SetDeepWiki(deepWikiFixture()); err != nil {
			t.Fatal(err)
		}
		if err := r.SetDeepWiki(client); err != nil || len(r.Definitions()) != 4 {
			t.Fatal("nil did not disable client")
		}
	}
}

func TestRemoteGateAndAuthorization(t *testing.T) {
	for _, name := range []string{"deepwiki_read_wiki_structure", "deepwiki_read_wiki_contents", "deepwiki_ask_wiki_question"} {
		t.Run(name, func(t *testing.T) {
			r, f := remoteRegistry(t)
			authCalls := 0
			r.Authorize = func(context.Context, deepseek.ToolCall) bool {
				authCalls++
				return true // -yes equivalent, never a workflow-gate override.
			}
			c := remoteCall(name)
			for _, phase := range []string{"default-locked", "plan", "await", "terminal"} {
				if phase != "default-locked" {
					r.SetBusinessAllowed(false)
				}
				if err := r.Validate(c); !errors.Is(err, ErrBusinessLocked) {
					t.Fatalf("%s Validate: %v", phase, err)
				}
				if got := r.Execute(context.Background(), c); got != ErrorResult(ErrBusinessLocked) {
					t.Fatalf("%s Execute: %s", phase, got)
				}
			}
			if f.calls != 0 || authCalls != 0 {
				t.Fatal("locked call reached authorization or remote")
			}
			r.SetBusinessAllowed(true)
			if err := r.Validate(c); err != nil || f.calls != 0 || authCalls != 0 {
				t.Fatalf("preflight: %v, calls=%d, auth=%d", err, f.calls, authCalls)
			}
			r.SetBusinessAllowed(false)
			if got := r.Execute(context.Background(), c); got != ErrorResult(ErrBusinessLocked) || f.calls != 0 {
				t.Fatal("Execute trusted stale preflight")
			}
			r.SetBusinessAllowed(true)
			for _, auth := range []Authorize{nil, func(context.Context, deepseek.ToolCall) bool { return false }} {
				r.Authorize = auth
				if got := r.Execute(context.Background(), c); got != ErrorResult(errors.New("permission denied")) || f.calls != 0 {
					t.Fatalf("unauthorized call: %s", got)
				}
			}
			r.Authorize = func(ctx context.Context, got deepseek.ToolCall) bool {
				authCalls++
				if got != c || ctx.Err() != nil || f.calls != 0 {
					t.Fatal("authorization received wrong call or happened after remote")
				}
				return true
			}
			f.onCall = func(ctx context.Context, gotName, raw string) {
				if authCalls != 1 || ctx.Err() != nil || !r.businessAllowed || gotName != name || raw != c.Function.Arguments {
					t.Fatal("remote call preceded approval or changed arguments")
				}
			}
			before := f.validations
			got := r.Execute(context.Background(), c)
			if f.calls != 1 || f.validations != before+1 || !strings.Contains(got, `"text":"wiki text"`) {
				t.Fatalf("approved execution did not revalidate and call once: %s", got)
			}
		})
	}
}

func TestRemoteAuthorizationRechecks(t *testing.T) {
	for _, action := range []string{"cancel-before", "deadline-before", "cancel-during", "close-gate", "replace", "detach"} {
		t.Run(action, func(t *testing.T) {
			r, f := remoteRegistry(t)
			r.SetBusinessAllowed(true)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			authCalls := 0
			want := context.Canceled.Error()
			switch action {
			case "cancel-before":
				cancel()
			case "deadline-before":
				var stop context.CancelFunc
				ctx, stop = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				defer stop()
				want = context.DeadlineExceeded.Error()
			case "close-gate":
				want = ErrBusinessLocked.Error()
			case "replace", "detach":
				want = "DeepWiki: registration changed during authorization"
			}
			replacement := deepWikiFixture()
			r.Authorize = func(context.Context, deepseek.ToolCall) bool {
				authCalls++
				switch action {
				case "cancel-during":
					cancel()
				case "close-gate":
					r.SetBusinessAllowed(false)
				case "replace":
					if err := r.SetDeepWiki(replacement); err != nil {
						t.Fatal(err)
					}
				case "detach":
					if err := r.SetDeepWiki(nil); err != nil {
						t.Fatal(err)
					}
				}
				return true
			}
			if got := r.Execute(ctx, remoteCall("deepwiki_read_wiki_contents")); got != ErrorResult(errors.New(want)) {
				t.Fatalf("recheck: %s", got)
			}
			if f.calls != 0 || replacement.calls != 0 ||
				(strings.HasSuffix(action, "-before") && authCalls != 0) {
				t.Fatal("canceled/revoked execution reached authorization or remote")
			}
		})
	}
}

func TestRemoteLocalPreflight(t *testing.T) {
	r, f := remoteRegistry(t)
	r.SetBusinessAllowed(true)
	authCalls := 0
	r.Authorize = func(context.Context, deepseek.ToolCall) bool { authCalls++; return true }
	// Simulate the existing Agent's all-calls preflight, without executing a
	// partial batch. Validated calls must not cause network or authorization.
	batch := []deepseek.ToolCall{
		remoteCall("deepwiki_read_wiki_structure"), remoteCall("deepwiki_ask_wiki_question"),
		toolCall("deepwiki_read_wiki_contents", `{"repoName":null}`),
	}
	for i, c := range batch {
		if err := r.Validate(c); (err != nil) != (i == 2) {
			t.Fatalf("batch validation %d: %v", i, err)
		}
	}
	for _, name := range []string{"deepwiki_unknown", "deepwiki_ask_question", "read_wiki_contents", "propose_plan"} {
		before := f.validations
		c := remoteCall(name)
		if err := r.Validate(c); err == nil || err.Error() != "unknown tool" {
			t.Fatalf("unknown Validate: %v", err)
		}
		if got := r.Execute(context.Background(), c); got != ErrorResult(errors.New("unknown tool")) || f.validations != before {
			t.Fatalf("unknown Execute: %s", got)
		}
	}
	f.validateErr = errors.New("SECRET header/session \x1b[31m")
	for _, allowed := range []bool{false, true} {
		r.SetBusinessAllowed(allowed)
		c := remoteCall("deepwiki_read_wiki_structure")
		want := "DeepWiki: invalid or unavailable tool arguments"
		if err := r.Validate(c); err == nil || err.Error() != want {
			t.Fatalf("invalid arguments must precede gate and be sanitized: %v", err)
		}
		if got := r.Execute(context.Background(), c); got != ErrorResult(errors.New(want)) {
			t.Fatalf("invalid Execute: %s", got)
		}
	}
	if f.calls != 0 || authCalls != 0 {
		t.Fatal("preflight/invalid arguments caused call or authorization")
	}
}

func TestRemoteResultsBoundedAndSanitized(t *testing.T) {
	for _, tc := range []struct {
		name                string
		result              mcp.Result
		err                 error
		wantText, wantError string
		truncated           bool
	}{
		{"success", mcp.Result{Source: "spoofed", Text: "中文 wiki"}, nil, "中文 wiki", "", false},
		{"remote-error", mcp.Result{Text: "untrusted remote details \x1b[31m", IsError: true, Error: "remote_tool_error"},
			errors.New("SECRET transport details"), "untrusted remote details \x1b[31m", "remote_tool_error", false},
		{"escaped-error-bound", mcp.Result{Text: strings.Repeat("\x01", mcp.MaxResultTextBytes+1), IsError: true, Error: "remote_tool_error"},
			errors.New("remote failure"), strings.Repeat("\x01", mcp.MaxResultTextBytes), "remote_tool_error", true},
		{"utf8-bound", mcp.Result{Text: strings.Repeat("中", mcp.MaxResultTextBytes/3+1)}, nil,
			strings.Repeat("中", mcp.MaxResultTextBytes/3), "", true},
		{"client-error", mcp.Result{Text: "SECRET response", IsError: true, Error: "call_failed"},
			errors.New("SECRET header/session"), "", "call_failed", false},
		{"bare-error", mcp.Result{Text: "SECRET"}, errors.New("SECRET"), "", "call_failed", false},
		{"invalid-classification", mcp.Result{IsError: true, Error: "SECRET"}, errors.New("SECRET"), "", "invalid_result", false},
		{"nul-result", mcp.Result{Text: "unsafe\x00"}, nil, "", "invalid_result", false},
		{"invalid-utf8", mcp.Result{Text: string([]byte{0xff})}, nil, "", "invalid_result", false},
		{"inconsistent", mcp.Result{Error: "call_failed"}, nil, "", "invalid_result", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, f := remoteRegistry(t)
			r.SetBusinessAllowed(true)
			r.Authorize = func(context.Context, deepseek.ToolCall) bool { return true }
			f.result, f.callErr = tc.result, tc.err
			raw := r.Execute(context.Background(), remoteCall("deepwiki_read_wiki_structure"))
			var got mcp.Result
			if err := json.Unmarshal([]byte(raw), &got); err != nil {
				t.Fatal(err)
			}
			if got.Source != "DeepWiki" || got.Text != tc.wantText || got.Error != tc.wantError ||
				got.IsError != (tc.wantError != "") || got.Truncated != tc.truncated || f.calls != 1 {
				t.Fatalf("result mismatch: source=%s, text bytes=%d, error=%s, truncated=%v", got.Source, len(got.Text), got.Error, got.Truncated)
			}
			if len(raw) > mcp.MaxResultJSONBytes || len(got.Text) > mcp.MaxResultTextBytes ||
				!utf8.ValidString(got.Text) || strings.Contains(raw, "SECRET") || strings.ContainsRune(raw, '\x1b') {
				t.Fatal("result exceeded bounds or exposed raw error/control text")
			}
		})
	}
}
