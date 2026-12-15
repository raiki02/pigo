//go:build measure

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pigo/internal/agent"
	"pigo/internal/config"
	"pigo/internal/deepseek"
	"pigo/internal/session"
	"pigo/internal/tools"
)

type planReplay struct {
	calls []deepseek.ToolCall
	step  int
}

func (p *planReplay) Stream(_ context.Context, messages []deepseek.Message, _ []deepseek.ToolDefinition, _ deepseek.StreamOptions) (deepseek.Response, error) {
	p.step++
	m := deepseek.Message{Role: "assistant", Content: "complete"}
	switch p.step {
	case 1:
		m.Content = ""
		m.ToolCalls = p.calls
		return deepseek.Response{Message: m, FinishReason: "tool_calls"}, nil
	case 2:
		captured, denied := 0, 0
		for _, v := range messages {
			if v.Role != "tool" || !strings.Contains(v.Content, `"executed":false`) {
				continue
			}
			if strings.Contains(v.Content, `"status":"captured"`) {
				captured++
			}
			if v.ToolCallID == "blocked" && strings.Contains(v.Content, `"code":"denied"`) {
				denied++
			}
		}
		if captured != 14 || denied != 1 {
			return deepseek.Response{}, fmt.Errorf("captured=%d denied=%d", captured, denied)
		}
		m.Content = "apply approved files only"
	}
	return deepseek.Response{Message: m, FinishReason: "stop"}, nil
}

// Only the input decisions and model are scripted. Count actual CLI prompts,
// not visits to Confirm (which also performs the session cache lookup).
func TestMeasurePermissions(t *testing.T) {
	for round := 1; round <= 30; round++ {
		for _, paths := range []int{1, 4, 12} {
			once := measurePlan(t, round, paths, false)
			sessionPrompts := measurePlan(t, round, paths, true)
			if once != 14 || sessionPrompts != paths+2 {
				t.Fatalf("paths=%d once=%d session=%d", paths, once, sessionPrompts)
			}
			t.Logf("DATA permissions,%d,%d,%d,%d", round, paths, once, sessionPrompts)
		}
	}
}

func measurePlan(t *testing.T, round, paths int, remember bool) int {
	t.Helper()
	dir := t.TempDir()
	store, err := session.Open("", dir, "fake")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	r, err := tools.New(dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := &planReplay{}
	want := map[string]string{}
	for i := range 15 {
		name := fmt.Sprintf("doc%d", (i+round)%paths)
		id := fmt.Sprint(i)
		if i >= 12 {
			name = "review"
		}
		if i == 14 {
			name, id = "blocked", "blocked"
		}
		text := fmt.Sprintf("round%d-step%d", round, i)
		if i < 14 {
			want[name] = text
		}
		p.calls = append(p.calls, deepseek.ToolCall{ID: id, Type: "function", Function: deepseek.FunctionCall{Name: "write", Arguments: fmt.Sprintf(`{"path":%q,"content":%q}`, name, text)}})
	}
	answers := strings.Repeat("y\n", 14)
	if remember {
		answers = strings.Repeat("session\n", paths) + "yes\nyes\n"
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	in := newInput(ctx, strings.NewReader(answers))
	var log bytes.Buffer
	grants := make(fileGrants)
	policy := config.Permissions{Mode: "default", Rules: []config.PermissionRule{{Action: "ask", Tool: "write", Pattern: "review"}, {Action: "deny", Tool: "write", Pattern: "blocked"}}}
	if err := r.ConfigurePermissions(policy, func(ctx context.Context, req tools.PermissionRequest) bool {
		return grants.confirm(ctx, in, &log, r, req)
	}); err != nil {
		t.Fatal(err)
	}
	a, err := agent.NewWithMode(p, r, store, 4, session.ModePlan)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.RunTurn(ctx, "plan edits"); err != nil {
		t.Fatal(err)
	}
	if log.Len() != 0 || len(r.PendingOperations()) != 14 || a.LatestWorkflow().Phase != session.PhaseAwaitingApproval {
		t.Fatal("not staged correctly")
	}
	for name := range want {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatal("premature write", name)
		}
	}
	if err = a.ExecutePlan(ctx); err != nil {
		t.Fatal(err)
	}
	if a.LatestWorkflow().Phase != session.PhaseFinished || len(r.PendingOperations()) != 0 || strings.Count(log.String(), "explicit ask rule") != 2 {
		t.Fatal("missing recheck")
	}
	if _, err := os.Stat(filepath.Join(dir, "blocked")); !os.IsNotExist(err) {
		t.Fatal("blocked file exists")
	}
	for name, value := range want {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != value {
			t.Fatal(name, err)
		}
	}
	return strings.Count(log.String(), "Allow?")
}
