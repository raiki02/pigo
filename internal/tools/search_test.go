package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pigo/internal/config"
)

func searchRegistry(t *testing.T, mode string, rules ...config.PermissionRule) *Registry {
	t.Helper()
	r, err := New(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ConfigurePermissions(config.Permissions{Mode: mode, Rules: rules}, nil); err != nil {
		t.Fatal(err)
	}
	r.SetBusinessAllowed(true)
	return r
}

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLsBasicFilteringAndLimits(t *testing.T) {
	r := searchRegistry(t, "default")
	root := r.Workdir
	writeTestFile(t, root, "a.go", "package main\n")
	writeTestFile(t, root, "b/file.txt", "hello\n")
	writeTestFile(t, root, "alpha/inner.go", "package alpha\n")
	writeTestFile(t, root, "z/note.md", "z\n")
	writeTestFile(t, root, ".git/config", "secret\n")
	writeTestFile(t, root, ".pigo/sessions/s.jsonl", "secret\n")
	writeTestFile(t, root, ".env", "secret=1\n")
	writeTestFile(t, root, ".claude/settings.json", "{}\n")
	writeTestFile(t, root, "mcp.json", "{}\n")
	outside := t.TempDir()
	writeTestFile(t, outside, "out.txt", "outside\n")
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}

	raw := r.Execute(t.Context(), toolCall("ls", `{"path":"."}`))
	var got struct {
		Path    string `json:"path"`
		Entries []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			Size *int64 `json:"size"`
		} `json:"entries"`
		Truncated bool `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err, raw)
	}
	if got.Path != "." || got.Truncated {
		t.Fatalf("unexpected header: %+v", got)
	}
	want := []string{"alpha", "b", "z", "a.go"}
	if len(got.Entries) != len(want) {
		t.Fatalf("entries=%+v raw=%s", got.Entries, raw)
	}
	for i, w := range want {
		if got.Entries[i].Path != w {
			t.Fatalf("entry %d = %q, want %q (all=%+v)", i, got.Entries[i].Path, w, got.Entries)
		}
	}
	if got.Entries[0].Type != "dir" || got.Entries[3].Type != "file" || got.Entries[3].Size == nil || *got.Entries[3].Size != int64(len("package main\n")) {
		t.Fatalf("unexpected types/sizes: %+v", got.Entries)
	}

	raw = r.Execute(t.Context(), toolCall("ls", `{"path":"b"}`))
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != 1 || got.Entries[0].Path != "b/file.txt" {
		t.Fatalf("subdir ls=%s", raw)
	}

	raw = r.Execute(t.Context(), toolCall("ls", `{"limit":2}`))
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != 2 || !got.Truncated {
		t.Fatalf("limit ls=%s", raw)
	}

	if got := r.Execute(t.Context(), toolCall("ls", `{"path":"missing"}`)); Inspect(got).Code != "not_found" {
		t.Fatalf("missing ls=%s", got)
	}
	if got := r.Execute(t.Context(), toolCall("ls", `{"path":"a.go"}`)); !Inspect(got).Failed() {
		t.Fatalf("file ls should fail: %s", got)
	}
	if got := r.Execute(t.Context(), toolCall("ls", `{"path":"../"}`)); !Inspect(got).Failed() {
		t.Fatalf("escape ls=%s", got)
	}
}

func TestGlobPatternsLimitsAndSafety(t *testing.T) {
	r := searchRegistry(t, "default")
	root := r.Workdir
	writeTestFile(t, root, "a.go", "package main\n")
	writeTestFile(t, root, "pkg/b.go", "package pkg\n")
	writeTestFile(t, root, "pkg/sub/c.go", "package sub\n")
	writeTestFile(t, root, "pkg/readme.md", "readme\n")
	writeTestFile(t, root, ".env", "secret\n")
	writeTestFile(t, root, "pkg/.env", "secret\n")
	outside := t.TempDir()
	writeTestFile(t, outside, "out.go", "package outside\n")
	if err := os.Symlink(outside, filepath.Join(root, "pkg", "escape")); err != nil {
		t.Fatal(err)
	}

	var got struct {
		Path      string   `json:"path"`
		Pattern   string   `json:"pattern"`
		Matches   []string `json:"matches"`
		Truncated bool     `json:"truncated"`
	}
	cases := []struct {
		args string
		want []string
	}{
		{`{"pattern":"**/*.go"}`, []string{"a.go", "pkg/b.go", "pkg/sub/c.go"}},
		{`{"pattern":"*.go"}`, []string{"a.go"}},
		{`{"pattern":"**/*.go","path":"pkg"}`, []string{"pkg/b.go", "pkg/sub/c.go"}},
		{`{"pattern":"./**/*.go"}`, []string{"a.go", "pkg/b.go", "pkg/sub/c.go"}},
		{`{"pattern":"**/*.md"}`, []string{"pkg/readme.md"}},
	}
	for _, tc := range cases {
		raw := r.Execute(t.Context(), toolCall("glob", tc.args))
		if Inspect(raw).Failed() {
			t.Fatalf("glob %s failed: %s", tc.args, raw)
		}
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatal(err, raw)
		}
		if len(got.Matches) != len(tc.want) {
			t.Fatalf("glob %s = %+v, want %v", tc.args, got.Matches, tc.want)
		}
		for i := range tc.want {
			if got.Matches[i] != tc.want[i] {
				t.Fatalf("glob %s = %+v, want %v", tc.args, got.Matches, tc.want)
			}
		}
	}

	raw := r.Execute(t.Context(), toolCall("glob", `{"pattern":"**/*.go","limit":2}`))
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Matches) != 2 || !got.Truncated || got.Matches[0] != "a.go" || got.Matches[1] != "pkg/b.go" {
		t.Fatalf("limit glob=%+v raw=%s", got, raw)
	}

	for _, bad := range []string{`{"pattern":"../*.go"}`, `{"pattern":"/tmp/*.go"}`, `{"pattern":"[invalid"}`, `{"pattern":""}`} {
		if err := r.Validate(toolCall("glob", bad)); err == nil {
			t.Fatalf("expected invalid glob rejected: %s", bad)
		}
	}
	if got := r.Execute(t.Context(), toolCall("glob", `{"pattern":"**/*.go","path":"missing"}`)); Inspect(got).Code != "not_found" {
		t.Fatalf("missing base glob=%s", got)
	}
	if got := r.Execute(t.Context(), toolCall("glob", `{"pattern":"**/*.go","path":"a.go"}`)); !Inspect(got).Failed() {
		t.Fatalf("file base glob should fail: %s", got)
	}
}

func TestGrepFeaturesContextAndFilters(t *testing.T) {
	r := searchRegistry(t, "default")
	root := r.Workdir
	writeTestFile(t, root, "main.go", "package main\nfunc GetRankByTerm() {\n\t// TODO rank\n}\n")
	writeTestFile(t, root, "pkg/rank.go", "package pkg\nfunc GetRankByTerm() {}\nfunc other() {}\n")
	writeTestFile(t, root, "notes.txt", "GetRankByTerm note\n")
	writeTestFile(t, root, "binary.bin", "GetRankByTerm\x00binary")
	writeTestFile(t, root, "invalid.txt", "GetRankByTerm\xff\xfe")
	writeTestFile(t, root, ".env", "GetRankByTerm=secret\n")
	writeTestFile(t, root, "pkg/.env", "GetRankByTerm=secret\n")
	writeTestFile(t, root, "secret.txt", "GetRankByTerm protected\n")
	if err := r.ProtectFile(filepath.Join(root, "secret.txt")); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	writeTestFile(t, outside, "out.txt", "GetRankByTerm outside\n")
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	huge := strings.Repeat(strings.Repeat("x", 1023)+"\n", 1100) // > MaxFile
	writeTestFile(t, root, "huge.txt", huge)

	var got struct {
		Path    string `json:"path"`
		Pattern string `json:"pattern"`
		Matches []struct {
			Path   string   `json:"path"`
			Line   int      `json:"line"`
			Text   string   `json:"text"`
			Before []string `json:"before"`
			After  []string `json:"after"`
		} `json:"matches"`
		MatchCount int  `json:"match_count"`
		Truncated  bool `json:"truncated"`
	}
	raw := r.Execute(t.Context(), toolCall("grep", `{"pattern":"GetRankByTerm"}`))
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err, raw)
	}
	if got.MatchCount != 3 || len(got.Matches) != 3 || got.Truncated {
		t.Fatalf("grep result=%s", raw)
	}
	var paths []string
	for _, m := range got.Matches {
		paths = append(paths, m.Path)
	}
	if strings.Join(paths, ",") != "main.go,notes.txt,pkg/rank.go" {
		t.Fatalf("grep paths=%v raw=%s", paths, raw)
	}
	if got.Matches[0].Line != 2 {
		t.Fatalf("unexpected line: %+v", got.Matches[0])
	}

	raw = r.Execute(t.Context(), toolCall("grep", `{"pattern":"GetRankByTerm","glob":"**/*.go"}`))
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if got.MatchCount != 2 || got.Matches[0].Path != "main.go" || got.Matches[1].Path != "pkg/rank.go" {
		t.Fatalf("glob-filtered grep=%s", raw)
	}

	raw = r.Execute(t.Context(), toolCall("grep", `{"pattern":"TODO","context":1}`))
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if got.MatchCount != 1 || got.Matches[0].Line != 3 {
		t.Fatalf("context grep=%s", raw)
	}
	if len(got.Matches[0].Before) != 1 || got.Matches[0].Before[0] != "func GetRankByTerm() {" ||
		len(got.Matches[0].After) != 1 || got.Matches[0].After[0] != "}" {
		t.Fatalf("unexpected context: %+v", got.Matches[0])
	}

	raw = r.Execute(t.Context(), toolCall("grep", `{"pattern":"GetRankByTerm","limit":1}`))
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if got.MatchCount != 1 || !got.Truncated {
		t.Fatalf("limit grep=%s", raw)
	}

	// Empty result is a normal success.
	raw = r.Execute(t.Context(), toolCall("grep", `{"pattern":"does-not-exist-xyz"}`))
	if Inspect(raw).Failed() || !strings.Contains(raw, `"match_count":0`) {
		t.Fatalf("empty grep=%s", raw)
	}
}

func TestGrepValidationAndExplicitSensitiveFile(t *testing.T) {
	r := searchRegistry(t, "default")
	root := r.Workdir
	writeTestFile(t, root, ".env", "SECRET_TOKEN=yes\n")

	for _, bad := range []string{`{"pattern":"("}`, `{"pattern":""}`, `{"pattern":"x","context":4}`, `{"pattern":"x","limit":201}`, `{"pattern":"x","glob":"../*"}`} {
		if err := r.Validate(toolCall("grep", bad)); err == nil {
			t.Fatalf("expected grep rejected: %s", bad)
		}
	}
	requireDenied(t, r.Execute(t.Context(), toolCall("grep", `{"pattern":"SECRET","path":".env"}`)))
	prompts := 0
	r.confirm = func(_ context.Context, q PermissionRequest) bool {
		prompts++
		if q.Reason != "sensitive file" || q.Call.Function.Name != "grep" {
			t.Fatalf("unexpected prompt: %+v", q)
		}
		return true
	}
	raw := r.Execute(t.Context(), toolCall("grep", `{"pattern":"SECRET_TOKEN","path":".env"}`))
	if Inspect(raw).Failed() || prompts != 1 {
		t.Fatalf("explicit sensitive grep=%s prompts=%d", raw, prompts)
	}
	if got := r.Execute(t.Context(), toolCall("grep", `{"pattern":"x","path":"../"}`)); !Inspect(got).Failed() {
		t.Fatalf("escape grep=%s", got)
	}
	outside := t.TempDir()
	writeTestFile(t, outside, "out.txt", "SECRET outside\n")
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if got := r.Execute(t.Context(), toolCall("grep", `{"pattern":"SECRET","path":"escape/out.txt"}`)); !Inspect(got).Failed() {
		t.Fatalf("symlink escape grep=%s", got)
	}
}

func TestSearchOutputBudgetAndLineTruncation(t *testing.T) {
	r := searchRegistry(t, "default")
	var b strings.Builder
	for i := 0; i < 120; i++ {
		b.WriteString(strings.Repeat("a", 900))
		b.WriteString("MATCH\n")
	}
	writeTestFile(t, r.Workdir, "big.txt", b.String())

	raw := r.Execute(t.Context(), toolCall("grep", `{"pattern":"MATCH","limit":200}`))
	if Inspect(raw).Failed() {
		t.Fatal(raw)
	}
	if len(raw) > MaxOutput {
		t.Fatalf("result len=%d > %d", len(raw), MaxOutput)
	}
	var got struct {
		Matches   []grepMatch `json:"matches"`
		Truncated bool        `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err, raw)
	}
	if !got.Truncated || len(got.Matches) == 0 || len(got.Matches) >= 120 {
		t.Fatalf("expected budget truncation: matches=%d truncated=%v", len(got.Matches), got.Truncated)
	}

	long := strings.Repeat("x", 2000) + "END\n"
	writeTestFile(t, r.Workdir, "long.txt", long)
	raw = r.Execute(t.Context(), toolCall("grep", `{"pattern":"END","path":"long.txt"}`))
	if Inspect(raw).Failed() {
		t.Fatal(raw)
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Matches) != 1 || !got.Truncated || len(got.Matches[0].Text) > maxGrepLineBytes {
		t.Fatalf("line truncation failed: %+v raw=%s", got, raw)
	}
}

func TestSearchPermissionsPlanningAndSubView(t *testing.T) {
	r := searchRegistry(t, "default", config.PermissionRule{Action: "deny", Tool: "grep", Pattern: "private/**"})
	root := r.Workdir
	writeTestFile(t, root, "pub/a.txt", "needle\n")
	writeTestFile(t, root, "private/b.txt", "needle\n")

	// Default permission mode allows all three read-only search tools without prompts.
	if got := r.Execute(t.Context(), toolCall("ls", `{"path":"pub"}`)); Inspect(got).Failed() {
		t.Fatalf("default ls denied: %s", got)
	}
	if got := r.Execute(t.Context(), toolCall("glob", `{"pattern":"**/*.txt","path":"pub"}`)); Inspect(got).Failed() {
		t.Fatalf("default glob denied: %s", got)
	}
	if got := r.Execute(t.Context(), toolCall("grep", `{"pattern":"needle","path":"pub"}`)); Inspect(got).Failed() {
		t.Fatalf("default grep denied: %s", got)
	}
	requireDenied(t, r.Execute(t.Context(), toolCall("grep", `{"pattern":"needle","path":"private"}`)))

	// Planning mode allows read capability search tools.
	r2 := searchRegistry(t, "default")
	writeTestFile(t, r2.Workdir, "x.txt", "hello\n")
	r2.SetPlanningAllowed(true)
	if got := r2.Execute(t.Context(), toolCall("ls", `{"path":"."}`)); Inspect(got).Failed() {
		t.Fatalf("planning ls denied: %s", got)
	}
	if got := r2.Execute(t.Context(), toolCall("grep", `{"pattern":"hello"}`)); Inspect(got).Failed() {
		t.Fatalf("planning grep denied: %s", got)
	}

	// Child registry only sees allowlisted tools.
	child, err := r.SubRegistry([]string{"ls", "grep"})
	if err != nil {
		t.Fatal(err)
	}
	child.SetBusinessAllowed(true)
	if got := child.Execute(t.Context(), toolCall("ls", `{"path":"pub"}`)); Inspect(got).Failed() {
		t.Fatalf("child ls denied: %s", got)
	}
	if got := child.Execute(t.Context(), toolCall("glob", `{"pattern":"**"} `)); !Inspect(got).Failed() {
		t.Fatalf("child glob should be outside allowlist: %s", got)
	}
	if got := child.Execute(t.Context(), toolCall("read", `{"path":"pub/a.txt"}`)); !Inspect(got).Failed() {
		t.Fatalf("child read should be outside allowlist: %s", got)
	}
}

func TestSearchToolDefinitionsAndCapabilities(t *testing.T) {
	r := searchRegistry(t, "default")
	names := map[string]bool{}
	for _, def := range r.Definitions() {
		names[def.Function.Name] = true
	}
	for _, want := range []string{"ls", "glob", "grep", "read", "write", "edit", "bash"} {
		if !names[want] {
			t.Fatalf("missing tool definition %s", want)
		}
	}
	for _, name := range []string{"ls", "glob", "grep"} {
		cap, ok := r.Capability(name)
		if !ok || cap != "read" {
			t.Fatalf("capability %s = %v %v", name, cap, ok)
		}
		if err := r.Validate(toolCall(name, `{}`)); err == nil && name != "ls" {
			t.Fatalf("expected missing pattern rejected for %s", name)
		}
	}
}
