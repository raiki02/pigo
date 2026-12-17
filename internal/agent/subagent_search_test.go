package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"pigo/internal/config"
	"pigo/internal/deepseek"
	"pigo/internal/tools"
)

type subagentSearchModel struct {
	calls      int
	toolNames  []string
	toolOutput []string
}

func (m *subagentSearchModel) Stream(_ context.Context, msgs []deepseek.Message, defs []deepseek.ToolDefinition, _ deepseek.StreamOptions) (deepseek.Response, error) {
	m.calls++
	if m.calls == 1 {
		for _, def := range defs {
			m.toolNames = append(m.toolNames, def.Function.Name)
		}
		return requests(
			call("g1", "grep", `{"pattern":"GetRankByTerm","glob":"**/*.go"}`),
			call("l1", "ls", `{"path":"."}`),
		), nil
	}
	for _, msg := range msgs {
		if msg.Role == "tool" && (msg.ToolCallID == "g1" || msg.ToolCallID == "l1") {
			m.toolOutput = append(m.toolOutput, msg.Content)
		}
	}
	return done("found rank.go with grep and ls"), nil
}

func TestExploreSubagentCanSearchWorkspace(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "demo"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "demo", "rank.go"), []byte("package demo\nfunc GetRankByTerm() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("GetRankByTerm=secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	reg, err := tools.New(dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.ConfigurePermissions(config.Permissions{Mode: "default"}, nil); err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(tools.DelegateArguments{
		Task: "find rank implementation",
		Agents: []tools.AgentSpec{{
			Name:   "explorer",
			Role:   tools.RoleExplore,
			Prompt: "Search the workspace for GetRankByTerm and report the file path.",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	model := &subagentSearchModel{}
	d := &Dispatcher{Parent: reg, MaxSteps: 4, MaxParallel: 2, Model: model, Thinking: "disabled"}
	raw := d.Dispatch(t.Context(), string(args))
	var result struct {
		Results []struct {
			Name    string `json:"name"`
			Role    string `json:"role"`
			Status  string `json:"status"`
			Content string `json:"content"`
			Error   string `json:"error"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err, raw)
	}
	if len(result.Results) != 1 || result.Results[0].Status != "completed" || !strings.Contains(result.Results[0].Content, "found rank.go") {
		t.Fatalf("unexpected dispatch result: %s", raw)
	}
	if model.calls != 2 {
		t.Fatalf("expected two child model requests, got %d", model.calls)
	}
	for _, want := range []string{"read", "ls", "glob", "grep"} {
		if !slices.Contains(model.toolNames, want) {
			t.Fatalf("child allowed tools missing %s: %v", want, model.toolNames)
		}
	}
	for _, forbidden := range []string{"bash", "write", "edit", "dispatch_subagents"} {
		if slices.Contains(model.toolNames, forbidden) {
			t.Fatalf("explore child unexpectedly has %s: %v", forbidden, model.toolNames)
		}
	}
	var sawGrep, sawLS bool
	for _, out := range model.toolOutput {
		if strings.Contains(out, `"pattern":"GetRankByTerm"`) && strings.Contains(out, "demo/rank.go") && strings.Contains(out, `"match_count":1`) {
			sawGrep = true
		}
		if strings.Contains(out, `"entries"`) && strings.Contains(out, "demo") {
			sawLS = true
		}
	}
	if !sawGrep || !sawLS {
		t.Fatalf("missing tool outputs: grep=%v ls=%v outputs=%v", sawGrep, sawLS, model.toolOutput)
	}
	if strings.Contains(strings.Join(model.toolOutput, "\n"), "secret") {
		t.Fatalf("sensitive file leaked into search results: %v", model.toolOutput)
	}
}

type disallowedToolModel struct{ calls int }

func (m *disallowedToolModel) Stream(_ context.Context, _ []deepseek.Message, _ []deepseek.ToolDefinition, _ deepseek.StreamOptions) (deepseek.Response, error) {
	m.calls++
	return requests(call("b1", "bash", `{"command":"echo should-not-run"}`)), nil
}

func TestExploreSubagentCannotCallDisallowedTool(t *testing.T) {
	dir := t.TempDir()
	reg, err := tools.New(dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.ConfigurePermissions(config.Permissions{Mode: "bypassPermissions"}, nil); err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(tools.DelegateArguments{
		Task:   "attempt bash",
		Agents: []tools.AgentSpec{{Name: "explorer", Role: tools.RoleExplore, Prompt: "try bash"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	model := &disallowedToolModel{}
	d := &Dispatcher{Parent: reg, MaxSteps: 2, MaxParallel: 1, Model: model, Thinking: "disabled"}
	raw := d.Dispatch(t.Context(), string(args))
	var result struct {
		Results []struct {
			Status  string `json:"status"`
			Error   string `json:"error"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err, raw)
	}
	if len(result.Results) != 1 || result.Results[0].Status != "failed" || result.Results[0].Error != "model_failed" {
		t.Fatalf("expected failed disallowed tool: %s", raw)
	}
	if strings.Contains(result.Results[0].Content, "should-not-run") {
		t.Fatalf("disallowed tool content leaked: %s", raw)
	}
}
