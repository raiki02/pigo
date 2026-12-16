package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"pigo/internal/deepseek"
	"pigo/internal/tools"
)

type traceEvent struct {
	level  string
	event  string
	fields map[string]any
}

type traceRecorder struct {
	mu     sync.Mutex
	events []traceEvent
}

func (r *traceRecorder) trace(level, event string, fields map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	copied := make(map[string]any, len(fields))
	for k, v := range fields {
		copied[k] = v
	}
	r.events = append(r.events, traceEvent{level, event, copied})
}

func (r *traceRecorder) find(event string) []traceEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []traceEvent
	for _, ev := range r.events {
		if ev.event == event {
			out = append(out, ev)
		}
	}
	return out
}

func (r *traceRecorder) one(t *testing.T, event string) traceEvent {
	t.Helper()
	got := r.find(event)
	if len(got) != 1 {
		t.Fatalf("want exactly one %q event, got %d", event, len(got))
	}
	return got[0]
}

func TestTraceSuccessfulTurnAndTool(t *testing.T) {
	n := 0
	a := testAgent(t, func(m []deepseek.Message, summary bool) (deepseek.Response, error) {
		n++
		if n == 1 {
			return requests(call("r1", "read", `{"path":"f.txt"}`)), nil
		}
		return done("ok"), nil
	})
	if err := os.WriteFile(filepath.Join(a.Tools.Workdir, "f.txt"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	a.Tools.Authorize = func(context.Context, deepseek.ToolCall) bool { return true }
	rec := &traceRecorder{}
	a.Trace = rec.trace
	if err := a.RunTurn(t.Context(), "hello"); err != nil {
		t.Fatal(err)
	}
	begin := rec.one(t, "turn.begin")
	if begin.level != "info" || begin.fields["task_id"] != 1 || begin.fields["mode"] != "auto" ||
		begin.fields["phase"] != "auto_active" || begin.fields["input_bytes"] != 5 {
		t.Fatalf("turn.begin %+v", begin)
	}
	reqs := rec.find("model.request")
	if len(reqs) != 2 || reqs[0].fields["step"] != 0 || reqs[1].fields["step"] != 1 {
		t.Fatalf("model.request: %+v", reqs)
	}
	if _, ok := reqs[0].fields["messages_bytes"].(int); !ok {
		t.Fatalf("missing messages_bytes: %+v", reqs[0].fields)
	}
	resps := rec.find("model.response")
	if len(resps) != 2 || resps[0].fields["finish_reason"] != "tool_calls" || resps[1].fields["finish_reason"] != "stop" {
		t.Fatalf("model.response: %+v", resps)
	}
	if got, _ := resps[0].fields["tool_calls"].([]string); len(got) != 1 || got[0] != "read" {
		t.Fatalf("tool_calls: %+v", resps[0].fields)
	}
	callEv := rec.one(t, "tool.call")
	if callEv.fields["name"] != "read" || callEv.fields["id"] != "r1" {
		t.Fatalf("tool.call %+v", callEv)
	}
	if preview, _ := callEv.fields["args_preview"].(string); !strings.Contains(preview, "f.txt") {
		t.Fatalf("args_preview %+v", callEv.fields)
	}
	resEv := rec.one(t, "tool.result")
	if resEv.fields["failed"] != false || resEv.fields["name"] != "read" {
		t.Fatalf("tool.result %+v", resEv)
	}
	if _, hasCode := resEv.fields["code"]; hasCode {
		t.Fatalf("unexpected code on success: %+v", resEv.fields)
	}
	stop := rec.one(t, "workflow.stop")
	if stop.fields["stopped_phase"] != "auto" || stop.fields["content_bytes"] != 2 {
		t.Fatalf("workflow.stop %+v", stop)
	}
	end := rec.one(t, "turn.end")
	if end.level != "info" || end.fields["task_id"] != 1 {
		t.Fatalf("turn.end %+v", end)
	}
	if _, hasErr := end.fields["error"]; hasErr {
		t.Fatalf("unexpected error: %+v", end.fields)
	}
}

func TestTraceDeniedToolResultRecordsCode(t *testing.T) {
	n := 0
	a := testAgent(t, func(m []deepseek.Message, summary bool) (deepseek.Response, error) {
		n++
		if n == 1 {
			return requests(call("w1", "write", `{"path":"out","content":"x"}`)), nil
		}
		return done("ok"), nil
	})
	a.Tools.Authorize = func(context.Context, deepseek.ToolCall) bool { return false }
	rec := &traceRecorder{}
	a.Trace = rec.trace
	if err := a.RunTurn(t.Context(), "write"); err != nil {
		t.Fatal(err)
	}
	resEv := rec.one(t, "tool.result")
	if resEv.fields["failed"] != true || resEv.fields["code"] != "denied" {
		t.Fatalf("tool.result %+v", resEv.fields)
	}
	if msg, _ := resEv.fields["error"].(string); !strings.Contains(msg, "permission denied") {
		t.Fatalf("error field: %+v", resEv.fields)
	}
}

func TestTraceModelErrorRetryEvents(t *testing.T) {
	n := 0
	a := testAgent(t, func(m []deepseek.Message, summary bool) (deepseek.Response, error) {
		n++
		if n == 1 {
			return deepseek.Response{}, &deepseek.TransientError{Status: 503}
		}
		return done("ok"), nil
	})
	rec := &traceRecorder{}
	a.Trace = rec.trace
	if err := a.RunTurn(t.Context(), "retry"); err != nil {
		t.Fatal(err)
	}
	errEv := rec.one(t, "model.error")
	if errEv.level != "error" || !strings.Contains(errEv.fields["error"].(string), "HTTP 503") {
		t.Fatalf("model.error %+v", errEv)
	}
	retryEv := rec.one(t, "model.retry")
	if retryEv.level != "warn" || retryEv.fields["status"] != 503 || retryEv.fields["attempt"] != 1 {
		t.Fatalf("model.retry %+v", retryEv)
	}
	if _, ok := retryEv.fields["wait_ms"]; !ok {
		t.Fatalf("missing wait_ms %+v", retryEv.fields)
	}
	if len(rec.find("model.request")) != 2 || len(rec.find("model.response")) != 1 {
		t.Fatal("unexpected request/response counts")
	}
}

func TestTraceInvalidResponseIsLogged(t *testing.T) {
	a := testAgent(t, func(m []deepseek.Message, summary bool) (deepseek.Response, error) {
		return deepseek.Response{FinishReason: "length", Message: deepseek.Message{Role: "assistant", Content: "cut"}}, nil
	})
	rec := &traceRecorder{}
	a.Trace = rec.trace
	err := a.RunTurn(t.Context(), "x")
	if err == nil || !strings.Contains(err.Error(), "abnormal finish reason") {
		t.Fatalf("err=%v", err)
	}
	inv := rec.one(t, "model.invalid_response")
	if inv.level != "error" || !strings.Contains(inv.fields["error"].(string), "abnormal finish reason") {
		t.Fatalf("model.invalid_response %+v", inv)
	}
	end := rec.one(t, "turn.end")
	if end.level != "error" || !strings.Contains(end.fields["error"].(string), "abnormal finish reason") {
		t.Fatalf("turn.end %+v", end)
	}
}

func TestTracePreflightRejected(t *testing.T) {
	n := 0
	a := testAgent(t, func(m []deepseek.Message, summary bool) (deepseek.Response, error) {
		n++
		if n == 1 {
			return requests(call("bad", "read", `{"offset":1}`)), nil
		}
		return done("ok"), nil
	})
	rec := &traceRecorder{}
	a.Trace = rec.trace
	if err := a.RunTurn(t.Context(), "x"); err != nil {
		t.Fatal(err)
	}
	rej := rec.one(t, "tool.preflight_rejected")
	if rej.level != "warn" || rej.fields["count"] != 1 {
		t.Fatalf("tool.preflight_rejected %+v", rej)
	}
	errs, _ := rej.fields["errors"].([]string)
	if len(errs) != 1 || !strings.Contains(errs[0], "invalid_call") {
		t.Fatalf("errors: %+v", rej.fields)
	}
	if len(rec.find("tool.call")) != 1 {
		t.Fatal("unexpected tool.call count")
	}
	resEv := rec.one(t, "tool.result")
	if resEv.fields["failed"] != true || resEv.fields["code"] != "invalid_call" {
		t.Fatalf("rejected tool.result %+v", resEv.fields)
	}
}

func TestTraceSubagentRawErrorAndComponent(t *testing.T) {
	dir := t.TempDir()
	reg, err := tools.New(dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	broken := script(func(m []deepseek.Message, summary bool) (deepseek.Response, error) {
		return deepseek.Response{}, errors.New("boom child failure")
	})
	rec := &traceRecorder{}
	d := &Dispatcher{Parent: reg, MaxSteps: 1, MaxParallel: 2, Model: broken, Thinking: "disabled", Trace: rec.trace}
	args, err := json.Marshal(tools.DelegateArguments{Task: "inspect", Agents: []tools.AgentSpec{
		{Name: "worker-one", Role: tools.RoleExplore, Prompt: "do it"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	raw := d.Dispatch(t.Context(), string(args))
	var parsed delegateResult
	if json.Unmarshal([]byte(raw), &parsed) != nil || len(parsed.Results) != 1 {
		t.Fatalf("bad result: %s", raw)
	}
	if parsed.Results[0].Status != "failed" || parsed.Results[0].Error != "model_failed" {
		t.Fatalf("classification changed: %+v", parsed.Results[0])
	}
	end := rec.one(t, "subagent.end")
	if end.level != "error" || end.fields["error_category"] != "model_failed" {
		t.Fatalf("subagent.end %+v", end.fields)
	}
	if text, _ := end.fields["error"].(string); !strings.Contains(text, "boom child failure") {
		t.Fatalf("raw error text missing: %+v", end.fields)
	}
	if len(rec.find("subagent.dispatch")) != 1 || len(rec.find("subagent.begin")) != 1 || len(rec.find("subagent.dispatch_done")) != 1 {
		t.Fatal("missing dispatch lifecycle events")
	}
	done := rec.one(t, "subagent.dispatch_done")
	if done.fields["failed"] != 1 || done.fields["completed"] != 0 {
		t.Fatalf("dispatch_done %+v", done.fields)
	}
	found := false
	for _, ev := range rec.find("turn.begin") {
		if ev.fields["component"] == "child:worker-one" {
			found = true
		}
	}
	if !found {
		t.Fatal("child events missing component label")
	}
}
