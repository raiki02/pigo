package tools

import (
	"context"
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"

	"pigo/internal/deepseek"
	"pigo/internal/mcp"
)

func TestRetryRead(t *testing.T) {
	for _, tc := range []struct {
		err      error
		attempts int
	}{{syscall.EAGAIN, 3}, {syscall.EINTR, 3}, {syscall.ESTALE, 3}, {os.ErrNotExist, 1}, {os.ErrPermission, 1}} {
		n := 0
		_, err := retryRead(t.Context(), func() (any, error) { n++; return nil, &os.PathError{Op: "read", Path: "x", Err: tc.err} })
		if !errors.Is(err, tc.err) || n != tc.attempts {
			t.Fatalf("%v: %d", err, n)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	n := 0
	_, err := retryRead(ctx, func() (any, error) { n++; cancel(); return nil, syscall.EAGAIN })
	if !errors.Is(err, context.Canceled) || n != 1 {
		t.Fatal(n, err)
	}
}
func TestCallBreaker(t *testing.T) {
	r, err := New(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.SetBusinessAllowed(true)
	var b Breakers
	c := deepseek.ToolCall{Function: deepseek.FunctionCall{Name: "read", Arguments: `{"path":"missing","offset":1}`}}
	for range 3 {
		if !strings.Contains(b.Run(t.Context(), r, c), "not_found") {
			t.Fatal("misclassified read")
		}
	}
	c.Function.Arguments = `{ "offset":1, "path":"missing" }`
	if !strings.Contains(b.Run(t.Context(), r, c), "circuit_open") {
		t.Fatal("did not block reordered equivalent invocation")
	}
	c.Function.Arguments = `{"path":"different"}`
	if !strings.Contains(b.Run(t.Context(), r, c), "not_found") {
		t.Fatal("blocked a corrected path")
	}
	if Inspect(`{"content":"error"}`).Failed() || !Inspect(`{"exit_code":1}`).Failed() || !Inspect(`{"timed_out":true}`).Failed() {
		t.Fatal("incorrect result classification")
	}
}

type failedRemote struct{ calls int }

func (f *failedRemote) Initialized() bool                      { return true }
func (f *failedRemote) Definitions() []deepseek.ToolDefinition { return nil }
func (f *failedRemote) ToolIdentity(string) (string, string, string, bool) {
	return "demo", "", "search", true
}
func (f *failedRemote) Validate(string, string) error { return nil }
func (f *failedRemote) Call(context.Context, string, string) (mcp.Result, error) {
	f.calls++
	return mcp.Result{IsError: true, Error: "call_failed", Text: "untrusted"}, errors.New("private data")
}
func TestRemoteFailureIsNotReplayed(t *testing.T) {
	f := &failedRemote{}
	r, err := New(t.TempDir(), 0, func(context.Context, deepseek.ToolCall) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	r.SetBusinessAllowed(true)
	name := mcp.ModelName("demo", "search")
	r.remoteTools = map[string]remoteRoute{name: {client: f, info: RemoteToolInfo{Source: "demo"}}}
	var b Breakers
	for i, arg := range []string{`{"x":1}`, `{"x":2}`, `{"x":3}`, `{"x":4}`} {
		result := b.Run(t.Context(), r, deepseek.ToolCall{Function: deepseek.FunctionCall{Name: name, Arguments: arg}})
		if strings.Contains(result, "private") || strings.Contains(result, "untrusted") || strings.Contains(result, "circuit_open") != (i == 3) || f.calls != min(i+1, 3) {
			t.Fatal(i, f.calls, result)
		}
	}
}
