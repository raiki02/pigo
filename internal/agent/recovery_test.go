package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"pigo/internal/deepseek"
	"pigo/internal/session"
	"pigo/internal/tools"
)

type script func([]deepseek.Message, bool) (deepseek.Response, error)

func (f script) Stream(_ context.Context, m []deepseek.Message, d []deepseek.ToolDefinition, o deepseek.StreamOptions) (deepseek.Response, error) {
	if len(d) == 0 && o.Thinking != "disabled" {
		return deepseek.Response{}, errors.New("summary thinking must be disabled")
	}
	return f(m, len(d) == 0)
}
func testAgent(t *testing.T, model script) *Agent {
	t.Helper()
	dir := t.TempDir()
	s, err := session.Open("", dir, "fake")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	reg, err := tools.New(dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(model, reg, s, 10)
	if err != nil {
		t.Fatal(err)
	}
	return a
}
func call(id, name, args string) deepseek.ToolCall {
	return deepseek.ToolCall{ID: id, Type: "function", Function: deepseek.FunctionCall{Name: name, Arguments: args}}
}
func requests(c ...deepseek.ToolCall) deepseek.Response {
	return deepseek.Response{FinishReason: "tool_calls", Message: deepseek.Message{Role: "assistant", ToolCalls: c}}
}
func done(text string) deepseek.Response {
	return deepseek.Response{FinishReason: "stop", Message: deepseek.Message{Role: "assistant", Content: text}}
}
func TestRejectedBatchCanBeCorrected(t *testing.T) {
	n, auth := 0, 0
	write := call("w", "write", `{"path":"out","content":"ok"}`)
	a := testAgent(t, func(m []deepseek.Message, summary bool) (deepseek.Response, error) {
		n++
		switch n {
		case 1:
			return requests(write, call("bad", "read", `{"offset":1}`)), nil
		case 2:
			if auth != 0 {
				t.Fatal("preflight ran a sibling")
			}
			for i, code := range []string{"batch_rejected", "invalid_call"} {
				got := m[len(m)-3+i]
				if got.ToolCallID != []string{"w", "bad"}[i] || !strings.Contains(got.Content, code) || !strings.Contains(got.Content, `"executed":false`) {
					t.Fatal(got)
				}
			}
			return requests(write), nil
		case 3:
			return deepseek.Response{}, &deepseek.TransientError{Status: 503}
		default:
			return done("ok"), nil
		}
	})
	a.Tools.Authorize = func(context.Context, deepseek.ToolCall) bool { auth++; return true }
	if err := a.RunTurn(t.Context(), "write once"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(a.Tools.Workdir, "out"))
	if err != nil || string(data) != "ok" || auth != 1 || n != 4 || len(a.Store.Pending()) != 0 {
		t.Fatalf("auth=%d calls=%d file=%s err=%v", auth, n, data, err)
	}
}
func TestInvalidProtocolStopsBeforeExecution(t *testing.T) {
	for _, bad := range []deepseek.ToolCall{call("w", "read", `{}`), call("x", "unknown", `{}`), call("x", "read", `{"path":`)} {
		a := testAgent(t, func([]deepseek.Message, bool) (deepseek.Response, error) {
			return requests(call("w", "write", `{"path":"out","content":"x"}`), bad), nil
		})
		a.Tools.Authorize = func(context.Context, deepseek.ToolCall) bool { t.Fatal("executed"); return false }
		if err := a.RunTurn(t.Context(), "x"); err == nil || len(a.Store.Load()) != 2 {
			t.Fatal("protocol error was persisted or ignored")
		}
	}
}

func TestMixedProposalNeedsCorrection(t *testing.T) {
	proposal := call("p", "propose_plan", `{"plan":"review changes"}`)
	n := 0
	a := testAgent(t, func(m []deepseek.Message, summary bool) (deepseek.Response, error) {
		n++
		switch n {
		case 1:
			return requests(proposal, call("w", "write", `{"path":"out","content":"x"}`)), nil
		case 2:
			if !strings.Contains(m[len(m)-3].Content, "invalid_call") || !strings.Contains(m[len(m)-2].Content, "batch_rejected") {
				t.Fatal("missing correction feedback")
			}
			return requests(proposal), nil
		default:
			t.Fatal("accepted proposal did not pause")
			return deepseek.Response{}, nil
		}
	})
	if err := a.SetMode(session.ModePlan); err != nil {
		t.Fatal(err)
	}
	if err := a.RunTurn(t.Context(), "plan"); err != nil {
		t.Fatal(err)
	}
	w := a.LatestWorkflow()
	if n != 2 || w == nil || w.Phase != session.PhaseAwaitingApproval || w.Plan == nil || len(a.Tools.PendingOperations()) != 0 {
		t.Fatal("only the corrected plan should be awaiting approval")
	}
	if text, err := a.Store.PlanText(*w.Plan); err != nil || text != "review changes" {
		t.Fatal(text, err)
	}
}

func TestCanceledPlanDoesNotLeakCapturedEdits(t *testing.T) {
	n := 0
	a := testAgent(t, func([]deepseek.Message, bool) (deepseek.Response, error) {
		n++
		if n == 1 {
			return requests(call("w", "write", `{"path":"out","content":"x"}`)), nil
		}
		return done("plan"), nil
	})
	if err := a.SetMode(session.ModePlan); err != nil {
		t.Fatal(err)
	}
	if err := a.RunTurn(t.Context(), "old"); err != nil || len(a.Tools.PendingOperations()) != 1 {
		t.Fatal(err)
	}
	if err := a.RunTurn(t.Context(), "new"); err != nil {
		t.Fatal(err)
	}
	if err := a.ExecutePlan(t.Context()); err != nil || len(a.Tools.PendingOperations()) != 0 {
		t.Fatal("stale edit", err)
	}
}
func TestRetryLimits(t *testing.T) {
	for _, tc := range []struct {
		steps, want int
		err         error
	}{
		{10, 3, &deepseek.TransientError{Status: 429}}, {1, 1, &deepseek.TransientError{Status: 503}},
		{10, 1, &deepseek.TransientError{Status: 429, RetryAfter: time.Minute}}, {10, 1, errors.New("SSE ended without DONE")},
	} {
		n := 0
		a := testAgent(t, func([]deepseek.Message, bool) (deepseek.Response, error) { n++; return deepseek.Response{}, tc.err })
		a.MaxSteps = tc.steps
		if err := a.RunTurn(t.Context(), "x"); !errors.Is(err, tc.err) || n != tc.want {
			t.Fatalf("calls=%d err=%v", n, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(waitForRetry(ctx, &deepseek.TransientError{}, 0), context.Canceled) {
		t.Fatal("backoff ignored cancellation")
	}
}
func TestReactiveCompaction(t *testing.T) {
	for _, tc := range []struct {
		auto, again bool
		want        int
	}{{true, false, 3}, {true, true, 3}, {false, false, 2}} {
		n, summaries, first := 0, 0, 0
		a := testAgent(t, func(m []deepseek.Message, summary bool) (deepseek.Response, error) {
			if summary {
				summaries++
				return done("historical notes"), nil
			}
			n++
			b, _ := json.Marshal(m)
			switch n {
			case 1:
				return done(strings.Repeat("old", 4096)), nil
			case 2:
				first = len(b)
				return deepseek.Response{}, deepseek.ErrContextLength
			case 3:
				if len(b) >= first || !strings.Contains(string(b), "goal-2") || !strings.Contains(string(b), "historical notes") {
					t.Fatal("bad retry view")
				}
				if tc.again {
					return deepseek.Response{}, deepseek.ErrContextLength
				}
			}
			return done("ok"), nil
		})
		a.Compaction.Auto = tc.auto
		if err := a.RunTurn(t.Context(), "old goal"); err != nil {
			t.Fatal(err)
		}
		err := a.RunTurn(t.Context(), "goal-2")
		if (tc.again || !tc.auto) != errors.Is(err, deepseek.ErrContextLength) || n != tc.want || summaries != tc.want-2 || (a.Store.LatestCompaction() != nil) != tc.auto {
			t.Fatalf("%+v err=%v calls=%d summaries=%d", tc, err, n, summaries)
		}
	}
}
func TestSummaryCircuitAndManualReset(t *testing.T) {
	attempts := 0
	a := testAgent(t, func(m []deepseek.Message, summary bool) (deepseek.Response, error) {
		if summary {
			attempts++
			if attempts <= 3 {
				return deepseek.Response{}, errors.New("summary failed")
			}
			return done("short"), nil
		}
		return done("finished"), nil
	})
	a.Compaction = CompactionOptions{Auto: true, TriggerBytes: 24 << 10, TargetBytes: 16 << 10}
	for _, m := range []deepseek.Message{{Role: "user", Content: "old"}, done(strings.Repeat("a", 32<<10)).Message} {
		if err := a.append(m); err != nil {
			t.Fatal(err)
		}
	}
	for range 5 {
		if err := a.RunTurn(t.Context(), "continue"); err != nil {
			t.Fatal(err)
		}
	}
	if attempts != 3 || a.Store.LatestCompaction() != nil || a.canCompact() {
		t.Fatalf("circuit failed, attempts=%d", attempts)
	}
	if err := a.Compact(t.Context()); err != nil || !a.canCompact() || a.Store.LatestCompaction() == nil {
		t.Fatal("manual reset failed", err)
	}
}
func TestMicroProjection(t *testing.T) {
	// Fixed synthetic history, no model or filesystem latency in this measurement.
	m := []deepseek.Message{{Role: "system", Content: "system"}, {Role: "user", Content: "inspect"}}
	for i := range 12 {
		id := fmt.Sprint(i)
		result, _ := json.Marshal(map[string]any{"content": strings.Repeat("x", 48<<10), "truncated": false})
		m = append(m, requests(call(id, "read", `{"path":"code"}`)).Message, deepseek.Message{Role: "tool", ToolCallID: id, Content: string(result)})
	}
	a := &Agent{Compaction: DefaultCompactionOptions()}
	original := cloneContext(m)
	size := func(view []deepseek.Message) int {
		t.Helper()
		if _, _, err := safeCuts(view); err != nil {
			t.Fatal(err)
		}
		b, err := serializedBudget(view, nil)
		if err != nil {
			t.Fatal(err)
		}
		return b.MessagesBytes
	}
	before := size(m)
	a.Compaction.Auto = false
	budgetOnly := size(a.requestView(m, nil, nil))
	a.Compaction.Auto = true
	v := a.requestView(m, nil, nil)
	after := size(v)
	t.Logf("messages JSON: original=%d budget_only=%d budget_and_micro=%d bytes (%.2f%% smaller than original)", before, budgetOnly, after, 100*(1-float64(after)/float64(before)))
	if !reflect.DeepEqual(original, m) {
		t.Fatal("request projection changed original history")
	}
	if budgetOnly >= before || after >= budgetOnly || after >= before/3 {
		t.Fatal("expected both budget and microcompaction to reduce this fixture")
	}
	for i := range 12 {
		if strings.Contains(v[3+2*i].Content, "microcompact") != (i < 9) {
			t.Fatal(i)
		}
	}
}
func TestBudgetPreservesErrorMetadata(t *testing.T) {
	text := strings.Repeat("测试\n\"<&&&", 5300)
	inner, _ := json.Marshal(text)
	outer, _ := json.Marshal(string(inner))
	if len(outer) <= toolPayloadBudget || len(text) > tools.MaxOutput {
		t.Fatal("invalid test fixture")
	}
	raw, _ := json.Marshal(map[string]any{"output": text, "exit_code": 1})
	m := []deepseek.Message{{Role: "tool", ToolCallID: "x", Content: string(raw)}}
	projectResults(m, false)
	var out tools.ProcessResult
	if json.Unmarshal([]byte(m[0].Content), &out) != nil || out.ExitCode != 1 || !out.Truncated || !strings.HasPrefix(text, out.Output) || !utf8.ValidString(out.Output) || len(out.Output) == 0 {
		t.Fatal("lost failure evidence")
	}
	s, _ := json.Marshal(out.Output)
	b, _ := json.Marshal(string(s))
	if len(b) > toolPayloadBudget {
		t.Fatal("escaped payload exceeded budget")
	}
}

func TestNewestBatchSharesBudget(t *testing.T) {
	var calls []deepseek.ToolCall
	var results []deepseek.Message
	for i := range 16 {
		id := fmt.Sprint(i)
		calls = append(calls, call(id, "read", `{"path":"code"}`))
		data, _ := json.Marshal(map[string]any{"content": strings.Repeat("x", 48<<10)})
		results = append(results, deepseek.Message{Role: "tool", ToolCallID: id, Content: string(data)})
	}
	m := append([]deepseek.Message{{Role: "system"}, requests(calls...).Message}, results...)
	m = append(m, deepseek.Message{Role: "user", Content: "task reference"})
	projectResults(m, true)
	total := 0
	for _, r := range m[2:18] {
		var v struct {
			Content   string
			Truncated bool
		}
		if err := json.Unmarshal([]byte(r.Content), &v); err != nil || !v.Truncated || len(v.Content) < 1024 {
			t.Fatal("missing preview", r.ToolCallID)
		}
		_, n := fitPayload(v.Content, toolPayloadBudget)
		total += n
	}
	if total > toolPayloadBudget {
		t.Fatal(total)
	}
}

func TestAutoCheckpointAndResume(t *testing.T) {
	summaries := 0
	a := testAgent(t, func(m []deepseek.Message, summary bool) (deepseek.Response, error) {
		if summary {
			summaries++
			return done("checkpoint"), nil
		}
		if !strings.Contains(m[1].Content, "checkpoint") || m[len(m)-1].Content != "new goal" {
			t.Fatal("missing summary or input")
		}
		return done("ok"), nil
	})
	a.Compaction = CompactionOptions{Auto: true, TriggerBytes: 24 << 10, TargetBytes: 16 << 10}
	for _, m := range []deepseek.Message{{Role: "user", Content: "old"}, requests(call("r", "read", `{"path":"code"}`)).Message, {Role: "tool", ToolCallID: "r", Content: `{"content":"` + strings.Repeat("x", 32<<10) + `"}`}, done("finished").Message} {
		if err := a.append(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.RunTurn(t.Context(), "new goal"); err != nil {
		t.Fatal(err)
	}
	s := a.Store.(*session.Store)
	if summaries != 1 || s.LatestCompaction() == nil || s.LatestCompaction().ThroughMessage != 4 {
		t.Fatal(summaries, s.LatestCompaction())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	restored, err := session.OpenExisting(s.Path, a.Tools.Workdir)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if !reflect.DeepEqual(s.LatestCompaction(), restored.LatestCompaction()) || len(restored.Pending()) != 0 || len(restored.Load()[3].Content) < 32<<10 {
		t.Fatal("lost original evidence or checkpoint")
	}
}
