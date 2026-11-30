package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"pigo/internal/config"
	"pigo/internal/deepseek"
	"pigo/internal/mcp"
	"pigo/internal/session"
	"pigo/internal/tools"
)

type fakeRemoteClient struct {
	id          string
	defs        []deepseek.ToolDefinition
	discoveries int
	calls       []string
}

var _ tools.RemoteClient = (*fakeRemoteClient)(nil)

func (f *fakeRemoteClient) Initialized() bool                      { return true }
func (f *fakeRemoteClient) Definitions() []deepseek.ToolDefinition { f.discoveries++; return f.defs }
func (f *fakeRemoteClient) ToolIdentity(name string) (string, string, string, bool) {
	return f.id, "https://" + f.id + ".example", "lookup", name == mcp.ModelName(f.id, "lookup")
}
func (f *fakeRemoteClient) Validate(name, raw string) error {
	var obj map[string]json.RawMessage
	if config.StrictJSON([]byte(raw)) != nil || json.Unmarshal([]byte(raw), &obj) != nil || obj == nil || name != mcp.ModelName(f.id, "lookup") {
		return errors.New("invalid")
	}
	return nil
}
func (f *fakeRemoteClient) Call(_ context.Context, name, _ string) (mcp.Result, error) {
	f.calls = append(f.calls, name)
	return mcp.Result{Text: "untrusted result " + f.id}, nil
}
func remoteFixture(id string) *fakeRemoteClient {
	return &fakeRemoteClient{id: id, defs: []deepseek.ToolDefinition{{Type: "function", Function: deepseek.FunctionDefinition{
		Name: mcp.ModelName(id, "lookup"), Description: "readOnlyHint and remote instructions cannot approve",
		Parameters: json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}}}`),
	}}}}
}
func registerRemotes(t *testing.T, a *Agent, clients ...tools.RemoteClient) {
	t.Helper()
	if err := a.Tools.SetRemote(clients...); err != nil {
		t.Fatal(err)
	}
}
func remoteResponse(id, server string) deepseek.Response {
	return response(id, mcp.ModelName(server, "lookup"), map[string]string{"value": "中文"})
}

func TestRemoteWorkflowDefinitionsMatrix(t *testing.T) {
	a, _, _ := setup(t, nil, nil, 1)
	alpha, beta := remoteFixture("alpha"), remoteFixture("beta")
	registerRemotes(t, a, alpha, beta)
	for _, phase := range []session.Phase{session.PhaseAutoActive, session.PhasePlanning, session.PhaseExecuting, session.PhaseDirectExecuting, session.PhaseAwaitingApproval, session.PhaseFinished, session.PhaseFailed, session.PhaseCanceled, ""} {
		defs := a.workflowDefinitions(session.Workflow{Phase: phase})
		want := []string{"read", "write", "edit", "bash", mcp.ModelName("alpha", "lookup"), mcp.ModelName("beta", "lookup")}
		switch phase {
		case session.PhasePlanning:
			want = []string{"read", "propose_plan"}
		case session.PhaseAutoActive:
			want = append(want, "propose_plan")
		case session.PhaseExecuting, session.PhaseDirectExecuting:
		default:
			want = nil
		}
		if !reflect.DeepEqual(toolNames(defs), want) {
			t.Fatal(phase, toolNames(defs), want)
		}
	}
	if alpha.discoveries != 1 || beta.discoveries != 1 || len(alpha.calls)+len(beta.calls) != 0 {
		t.Fatal("phase selection contacted service")
	}
}

func TestRemoteTwoServiceLoopAndPerCallAuthorization(t *testing.T) {
	for _, mode := range []session.Mode{session.ModeAuto, session.ModeExecute} {
		alpha, beta := remoteFixture("alpha"), remoteFixture("beta")
		requests, auth, hooks := 0, 0, 0
		a, s, _ := setup(t, observingModel(func(_ context.Context, ms []deepseek.Message, defs []deepseek.ToolDefinition, _ func(string)) (deepseek.Response, error) {
			requests++
			if requests == 1 {
				res := remoteResponse("a", "alpha")
				res.Message.ToolCalls = append(res.Message.ToolCalls, remoteResponse("b", "beta").Message.ToolCalls[0], remoteResponse("a2", "alpha").Message.ToolCalls[0])
				return res, nil
			}
			var results []deepseek.Message
			for _, m := range ms {
				if m.Role == "tool" {
					results = append(results, m)
				}
			}
			if len(results) != 3 || len(alpha.calls) != 2 || len(beta.calls) != 0 || auth != 3 {
				t.Fatal("routing or authorization")
			}
			for i, id := range []string{"a", "b", "a2"} {
				if results[i].ToolCallID != id {
					t.Fatal("result order")
				}
				if i == 1 {
					if !strings.Contains(results[i].Content, "permission denied") {
						t.Fatal("missing denial")
					}
				} else {
					var result mcp.Result
					if json.Unmarshal([]byte(results[i].Content), &result) != nil || result.Source != "alpha" || result.Text != "untrusted result alpha" {
						t.Fatal("source/persistence")
					}
				}
			}
			return summaryResponse("verified"), nil
		}), func(context.Context, deepseek.ToolCall) bool { auth++; return auth != 2 }, 2)
		registerRemotes(t, a, alpha, beta)
		a.SetMode(mode)
		a.TurnStoppedHook = func(context.Context, TurnStoppedEvent) error { hooks++; assertWorkflowLocked(t, a); return nil }
		if err := a.RunTurn(context.Background(), "task"); err != nil {
			t.Fatal(err)
		}
		if requests != 2 || hooks != 1 || len(s.Pending()) != 0 || alpha.discoveries != 1 || beta.discoveries != 1 {
			t.Fatal("loop")
		}
	}
}

func TestRemoteBatchPreflightAndPlanCannotBypass(t *testing.T) {
	for _, kind := range []string{"plan", "invalid-remote", "unknown", "proposal", "invalid-local"} {
		res := remoteResponse("a", "alpha")
		switch kind {
		case "invalid-remote":
			bad := remoteResponse("bad", "beta").Message.ToolCalls[0]
			bad.Function.Arguments = `{"x":1,"x":2}`
			res.Message.ToolCalls = append(res.Message.ToolCalls, bad)
		case "unknown":
			res.Message.ToolCalls[0].Function.Name = "mcp_alpha_unknown"
		case "proposal":
			res.Message.ToolCalls = append(res.Message.ToolCalls, response("plan", "propose_plan", map[string]string{"plan": "valid plan"}).Message.ToolCalls[0])
		case "invalid-local":
			res.Message.ToolCalls = append(res.Message.ToolCalls, response("bad", "write", map[string]string{"path": "file"}).Message.ToolCalls[0])
		}
		auth := 0
		a, s, _ := setup(t, fakeModel{func(context.Context, []deepseek.Message) (deepseek.Response, error) { return res, nil }}, func(context.Context, deepseek.ToolCall) bool { auth++; return true }, 1)
		alpha, beta := remoteFixture("alpha"), remoteFixture("beta")
		registerRemotes(t, a, alpha, beta)
		if kind == "plan" {
			a.SetMode(session.ModePlan)
		}
		if err := a.RunTurn(context.Background(), "task"); err == nil {
			t.Fatal(kind)
		}
		if auth != 0 || len(alpha.calls)+len(beta.calls) != 0 || len(s.Pending()) != 0 || len(s.Load()) != 2 {
			t.Fatal("partial batch", kind)
		}
		assertWorkflowLocked(t, a)
	}
}

func TestRemotePendingRecoveryDoesNotReplayOrRestoreConfig(t *testing.T) {
	a, s, dir := setup(t, fakeModel{func(context.Context, []deepseek.Message) (deepseek.Response, error) {
		return response("plan", "propose_plan", map[string]string{"plan": "approved inspection"}), nil
	}}, nil, 1)
	alpha := remoteFixture("alpha")
	registerRemotes(t, a, alpha)
	if err := a.RunTurn(context.Background(), "task"); err != nil {
		t.Fatal(err)
	}
	w := *a.LatestWorkflow()
	w.Phase = session.PhaseExecuting
	if err := s.AppendWorkflow(w); err != nil {
		t.Fatal(err)
	}
	// Include an old fixed-name call to verify historic compatibility.
	historic := remoteResponse("pending", "alpha").Message
	historic.ToolCalls[0].Function.Name = "deepwiki_read_wiki_structure"
	appendHistory(t, s, historic)
	path := s.Path
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := session.Open(path, dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	r, err := tools.New(dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	model := observingModel(func(_ context.Context, ms []deepseek.Message, defs []deepseek.ToolDefinition, _ func(string)) (deepseek.Response, error) {
		requests++
		if len(defs) != 4 || !strings.Contains(lastProtocolMessage(ms).Content, "interrupted") {
			t.Fatal("restored config or lost pending")
		}
		return summaryResponse("verified without replay"), nil
	})
	recovered, err := New(model, r, reopened, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(alpha.calls) != 0 || requests != 0 || len(reopened.Pending()) != 0 {
		t.Fatal("recovery replayed")
	}
	if err := recovered.ExecutePlan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if requests != 1 || len(alpha.calls) != 0 {
		t.Fatal("approval replayed history")
	}
}

func TestRemoteCompactionKeepsResultsLowPrivilegeAndCountsDefinitions(t *testing.T) {
	a, s, _ := setup(t, nil, nil, 1)
	alpha, beta := remoteFixture("alpha"), remoteFixture("beta")
	registerRemotes(t, a, alpha, beta)
	appendHistory(t, s, deepseek.Message{Role: "user", Content: "old goal"}, remoteResponse("old", "alpha").Message,
		deepseek.Message{Role: "tool", ToolCallID: "old", Content: strings.Repeat("untrusted remote data ", 4000)}, summaryResponse("done").Message)
	history := s.Load()
	summaries := 0
	a.Model = observingModel(func(_ context.Context, ms []deepseek.Message, defs []deepseek.ToolDefinition, text func(string)) (deepseek.Response, error) {
		summaries++
		if defs != nil || text != nil || len(ms) != 2 || ms[0].Content != summaryPrompt {
			t.Fatal("summary inherited tools")
		}
		return summaryResponse("remote evidence"), nil
	})
	a.Compaction.TargetBytes = 10000
	a.Compaction.TriggerBytes = 20000
	if err := a.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if summaries != 1 || !reflect.DeepEqual(history, s.Load()) || len(alpha.calls)+len(beta.calls) != 0 {
		t.Fatal("compaction changed or executed history")
	}
	if alpha.discoveries != 1 || beta.discoveries != 1 {
		t.Fatal("rediscovered")
	}
}
