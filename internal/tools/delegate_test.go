package tools

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestDelegateRoleDefaultsAndNarrowing(t *testing.T) {
	r := searchRegistry(t, "default")
	defaults := map[SubagentRole][]string{
		RoleExplore:  {"read", "ls", "glob", "grep"},
		RoleResearch: {"read", "ls", "glob", "grep"},
		RoleVerify:   {"read", "ls", "glob", "grep", "bash"},
		RoleCustom:   {"read", "write", "edit", "bash", "ls", "glob", "grep"},
	}
	for role, want := range defaults {
		got := DefaultRoleTools(role)
		if !slices.Equal(got, want) {
			t.Fatalf("role %s defaults=%v want %v", role, got, want)
		}
	}

	for _, role := range []SubagentRole{RoleExplore, RoleResearch, RoleVerify} {
		spec := AgentSpec{Name: "a", Role: role, Prompt: "x"}
		tools, err := r.RoleTools(spec)
		if err != nil {
			t.Fatal(role, err)
		}
		if !slices.Equal(tools, defaults[role]) {
			t.Fatalf("RoleTools %s=%v want %v", role, tools, defaults[role])
		}
	}

	// Explicit tools can only narrow a non-custom role.
	spec := AgentSpec{Name: "a", Role: RoleExplore, Prompt: "x", Tools: []string{"ls", "grep"}}
	got, err := r.RoleTools(spec)
	if err != nil || !slices.Equal(got, []string{"ls", "grep"}) {
		t.Fatalf("narrow explore=%v err=%v", got, err)
	}
	if _, err := r.RoleTools(AgentSpec{Name: "a", Role: RoleExplore, Prompt: "x", Tools: []string{"bash"}}); err == nil {
		t.Fatal("explore should not accept bash")
	}
	if _, err := r.RoleTools(AgentSpec{Name: "a", Role: RoleResearch, Prompt: "x", Tools: []string{"glob"}}); err != nil {
		t.Fatal("research should accept glob")
	}

	// Custom must explicitly select a nonempty subset, now including search tools.
	for _, bad := range [][]string{nil, {}, {"dispatch_subagents"}, {"unknown"}, {"ls", "ls"}} {
		if _, err := r.RoleTools(AgentSpec{Name: "a", Role: RoleCustom, Prompt: "x", Tools: bad}); err == nil {
			t.Fatalf("custom tools %v should be rejected", bad)
		}
	}
	for _, cut := range []AgentSpec{
		{Name: "a", Role: RoleCustom, Prompt: "x", Tools: []string{"ls", "glob", "grep"}},
		{Name: "a", Role: RoleCustom, Prompt: "x", Tools: []string{"read", "grep"}},
	} {
		if _, err := r.RoleTools(cut); err != nil {
			t.Fatalf("custom %v rejected: %v", cut.Tools, err)
		}
	}
}

func TestDelegateArgumentsAcceptSearchTools(t *testing.T) {
	raw := `{
		"task":"verify",
		"agents":[
			{"name":"explorer","role":"explore","prompt":"search","tools":["ls","glob","grep"]},
			{"name":"checker","role":"verify","prompt":"verify","tools":["read","grep","bash"]},
			{"name":"worker","role":"custom","prompt":"custom","tools":["ls","grep"]}
		]
	}`
	args, err := ParseDelegateArguments(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(args.Agents) != 3 || !slices.Equal(args.Agents[0].Tools, []string{"ls", "glob", "grep"}) {
		t.Fatalf("parsed=%+v", args)
	}
	if _, err := ParseDelegateArguments(`{"task":"t","agents":[{"name":"a","role":"explore","prompt":"p","tools":["grep","bash"]}]}`); err == nil {
		t.Fatal("explore+bash should be rejected")
	}
	if _, err := ParseDelegateArguments(`{"task":"t","agents":[{"name":"a","role":"custom","prompt":"p","tools":["search"]}]}`); err == nil {
		t.Fatal("unknown search tool should be rejected")
	}
}

func TestDelegateDefinitionListsSearchTools(t *testing.T) {
	def := DelegateDefinition()
	if def.Function.Name != "dispatch_subagents" {
		t.Fatalf("unexpected name %s", def.Function.Name)
	}
	var schema struct {
		Properties struct {
			Agents struct {
				Items struct {
					Properties struct {
						Tools struct {
							Items struct {
								Enum []string `json:"enum"`
							} `json:"items"`
						} `json:"tools"`
					} `json:"properties"`
				} `json:"items"`
			} `json:"agents"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(def.Function.Parameters, &schema); err != nil {
		t.Fatal(err)
	}
	enum := schema.Properties.Agents.Items.Properties.Tools.Items.Enum
	for _, want := range []string{"ls", "glob", "grep"} {
		if !slices.Contains(enum, want) {
			t.Fatalf("enum missing %s: %v", want, enum)
		}
	}
	if !strings.Contains(def.Function.Description, "explore=read/ls/glob/grep") {
		t.Fatalf("description missing updated roles: %s", def.Function.Description)
	}
}
