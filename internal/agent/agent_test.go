package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pigo/internal/deepseek"
	"pigo/internal/session"
	"pigo/internal/tools"
)

func TestFactoryProtectsActualSession(t *testing.T) {
	dir := t.TempDir()
	r, err := tools.New(dir, 0, func(context.Context, deepseek.ToolCall) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.Open(filepath.Join(dir, "active.jsonl"), dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := New(nil, r, s, 20); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(s.Path, filepath.Join(dir, "alias.jsonl")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"active.jsonl", "alias.jsonl"} {
		for _, name := range []string{"write", "edit"} {
			a := map[string]any{"path": path, "content": "overwritten"}
			if name == "edit" {
				a = map[string]any{"path": path, "old_text": "metadata", "new_text": "overwritten"}
			}
			c := response("w", name, a).Message.ToolCalls[0]
			if result := r.Execute(context.Background(), c); !strings.Contains(result, "session file is protected") {
				t.Fatal(result)
			}
		}
	}
	after, err := os.ReadFile(s.Path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("factory failed to protect session: %v", err)
	}
}

func TestRepeatedToolIDAcrossTurnsAndRecovery(t *testing.T) {
	requests := 0
	m := fakeModel{func(context.Context, []deepseek.Message) (deepseek.Response, error) {
		requests++
		if requests%2 == 1 {
			return response("call_0", "read", map[string]any{"path": "missing"}), nil
		}
		return deepseek.Response{Message: deepseek.Message{Role: "assistant", Content: "done"}, FinishReason: "stop"}, nil
	}}
	a, s, dir := setup(t, m, nil, 20)
	for i := 0; i < 2; i++ {
		if err := a.RunTurn(context.Background(), "task"); err != nil {
			t.Fatal(err)
		}
	}
	path := s.Path
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := session.Open(path, dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	a, err = New(m, a.Tools, recovered, 20)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.RunTurn(context.Background(), "task after recovery"); err != nil {
		t.Fatal(err)
	}
	if requests != 6 || len(recovered.Pending()) != 0 {
		t.Fatal(requests, recovered.Pending())
	}
}

type fakeModel struct {
	f func(context.Context, []deepseek.Message) (deepseek.Response, error)
}

func (f fakeModel) Stream(c context.Context, m []deepseek.Message, _ []deepseek.ToolDefinition, _ func(string)) (deepseek.Response, error) {
	return f.f(c, m)
}
func response(id, name string, args any) deepseek.Response {
	b, _ := json.Marshal(args)
	return deepseek.Response{Message: deepseek.Message{Role: "assistant", ToolCalls: []deepseek.ToolCall{{ID: id, Type: "function", Function: deepseek.FunctionCall{Name: name, Arguments: string(b)}}}}, FinishReason: "tool_calls"}
}
func setup(t *testing.T, m Model, auth tools.Authorize, steps int) (*Agent, *session.Store, string) {
	t.Helper()
	dir := t.TempDir()
	r, err := tools.New(dir, time.Second, auth)
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.Open("", dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	a, err := New(m, r, s, steps)
	if err != nil {
		t.Fatal(err)
	}
	return a, s, dir
}
func TestHTTPRepairLoop(t *testing.T) {
	step := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req deepseek.Request
		json.NewDecoder(r.Body).Decode(&req)
		if step > 0 && req.Messages[len(req.Messages)-1].Role != "tool" {
			t.Error("missing tool result")
		}
		if step == 3 && !strings.Contains(req.Messages[len(req.Messages)-1].Content, `"exit_code":1`) {
			t.Error("expected failing test")
		}
		var res deepseek.Response
		switch step {
		case 0:
			res = response("r", "read", map[string]any{"path": "value"})
		case 1:
			res = response("w", "write", map[string]any{"path": "value", "content": "wrong"})
		case 2:
			res = response("b", "bash", map[string]any{"command": "test \"$(< value)\" = fixed"})
		case 3:
			res = response("e", "edit", map[string]any{"path": "value", "old_text": "wrong", "new_text": "fixed"})
		case 4:
			res = response("b", "bash", map[string]any{"command": "test \"$(< value)\" = fixed"})
		default:
			res = deepseek.Response{Message: deepseek.Message{Role: "assistant", Content: "fixed and tested"}, FinishReason: "stop"}
		}
		step++
		var calls []any
		for i, c := range res.Message.ToolCalls {
			calls = append(calls, map[string]any{"index": i, "id": c.ID, "type": c.Type, "function": c.Function})
		}
		delta := map[string]any{"content": res.Message.Content}
		if len(calls) > 0 {
			delta["tool_calls"] = calls
		}
		b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": res.FinishReason}}})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
	}))
	defer srv.Close()
	client, _ := deepseek.NewClient(srv.URL, "fake", "test", time.Second)
	a, s, dir := setup(t, client, func(context.Context, deepseek.ToolCall) bool { return true }, 20)
	os.WriteFile(filepath.Join(dir, "value"), []byte("initial"), 0600)
	if err := a.RunTurn(context.Background(), "repair"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "value"))
	if string(b) != "fixed" || step != 6 || len(s.Pending()) != 0 {
		t.Fatal(string(b), step)
	}
}
func TestInvalidBatchAndLimits(t *testing.T) {
	for _, name := range []string{"unknown", "write"} {
		m := fakeModel{func(context.Context, []deepseek.Message) (deepseek.Response, error) {
			res := response("a", "write", map[string]any{"path": "first", "content": "no"})
			res.Message.ToolCalls = append(res.Message.ToolCalls, response("b", name, map[string]any{"path": "other", "bad": true}).Message.ToolCalls[0])
			return res, nil
		}}
		a, s, dir := setup(t, m, func(context.Context, deepseek.ToolCall) bool { return true }, 20)
		if err := a.RunTurn(context.Background(), "x"); err == nil {
			t.Fatal("accepted bad batch")
		}
		if _, err := os.Stat(filepath.Join(dir, "first")); !os.IsNotExist(err) {
			t.Fatal("side effect")
		}
		if len(s.Load()) != 2 {
			t.Fatal("saved invalid assistant")
		}
	}
	n := 0
	m := fakeModel{func(context.Context, []deepseek.Message) (deepseek.Response, error) {
		n++
		return response(fmt.Sprint(n), "read", map[string]any{"path": "missing"}), nil
	}}
	a, _, _ := setup(t, m, nil, 2)
	if err := a.RunTurn(context.Background(), "x"); err == nil || n != 2 {
		t.Fatal(err, n)
	}
	if err := a.RunTurn(context.Background(), strings.Repeat("x", MaxInput+1)); err == nil {
		t.Fatal("input limit")
	}
	if err := sizeCheck([]deepseek.Message{{Role: "user", Content: strings.Repeat("x", MaxMessages)}}); err == nil {
		t.Fatal("history limit")
	}
}
func TestCancelAndRecovery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := fakeModel{func(context.Context, []deepseek.Message) (deepseek.Response, error) {
		r := response("a", "write", map[string]any{"path": "first", "content": "no"})
		r.Message.ToolCalls = append(r.Message.ToolCalls, response("b", "write", map[string]any{"path": "second", "content": "no"}).Message.ToolCalls[0])
		return r, nil
	}}
	a, s, dir := setup(t, m, func(context.Context, deepseek.ToolCall) bool { cancel(); return true }, 20)
	if err := a.RunTurn(ctx, "x"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(s.Pending()) != 0 || len(s.Load()) != 5 {
		t.Fatal(s.Load())
	}
	for _, p := range []string{"first", "second"} {
		if _, err := os.Stat(filepath.Join(dir, p)); !os.IsNotExist(err) {
			t.Fatal("canceled write")
		}
	}
	path := s.Path
	s.Close()
	s2, err := session.Open(path, dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	s2.Append(response("crashed", "write", map[string]any{"path": "first", "content": "no"}).Message)
	a2, err := New(m, a.Tools, s2, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(a2.Store.Pending()) != 0 || !strings.Contains(s2.Load()[len(s2.Load())-1].Content, "interrupted") {
		t.Fatal(s2.Load())
	}
}
func TestContextAndTruncatedHTTP(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "README.md"), []byte("readme"), 0600)
	os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("agents"), 0600)
	s, err := initialContext(dir)
	if err != nil || !strings.Contains(s, "agents") || strings.Contains(s, "readme") {
		t.Fatal(s, err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"write","arguments":"{\"path\":\"x\",\"content\":\"no\"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n")
	}))
	defer srv.Close()
	c, _ := deepseek.NewClient(srv.URL, "fake", "m", time.Second)
	a, log, root := setup(t, c, func(context.Context, deepseek.ToolCall) bool { return true }, 20)
	if err := a.RunTurn(context.Background(), "x"); err == nil {
		t.Fatal("truncated")
	}
	if len(log.Load()) != 2 {
		t.Fatal("partial saved")
	}
	if _, err := os.Stat(filepath.Join(root, "x")); !os.IsNotExist(err) {
		t.Fatal("side effect")
	}
}

type failingLog struct {
	Log
	appends int
}

func (l *failingLog) Append(m deepseek.Message) error {
	l.appends++
	if l.appends >= 2 {
		return errors.New("disk failure")
	}
	return l.Log.Append(m)
}
func TestPersistenceStopsEffects(t *testing.T) {
	m := fakeModel{func(context.Context, []deepseek.Message) (deepseek.Response, error) {
		return response("a", "write", map[string]any{"path": "x", "content": "no"}), nil
	}}
	a, s, dir := setup(t, m, func(context.Context, deepseek.ToolCall) bool { return true }, 20)
	a.Store = &failingLog{Log: s}
	if err := a.RunTurn(context.Background(), "x"); err == nil {
		t.Fatal("disk failure")
	}
	if _, err := os.Stat(filepath.Join(dir, "x")); !os.IsNotExist(err) {
		t.Fatal("effect after failed persistence")
	}
}
