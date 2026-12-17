package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func loadMCPText(t *testing.T, text string) ([]MCPServer, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return LoadMCP(path, true)
}

func TestLoadMCPStdioValid(t *testing.T) {
	servers, err := loadMCPText(t, `{"mcpServers":{"local":{"type":"stdio","command":"/bin/echo","args":["a"],"env":{"TOKEN":"x"},"timeout":"5s","disabled":true}}}`)
	if err != nil || len(servers) != 1 {
		t.Fatalf("load: %+v %v", servers, err)
	}
	s := servers[0]
	if s.ID != "local" || s.Type != "stdio" || s.Command != "/bin/echo" || len(s.Args) != 1 || s.Args[0] != "a" ||
		s.Env["TOKEN"] != "x" || s.Timeout.String() != "5s" || !s.Disabled {
		t.Fatalf("unexpected server: %+v", s)
	}
}

func TestLoadMCPStdioInvalid(t *testing.T) {
	cases := []string{
		`{"mcpServers":{"s":{"type":"stdio"}}}`,
		`{"mcpServers":{"s":{"type":"stdio","command":"x","url":"http://localhost:1"}}}`,
		`{"mcpServers":{"s":{"type":"stdio","command":"x","headers":{}}}}`,
		`{"mcpServers":{"s":{"type":"http","url":"https://example.com/mcp","command":"x"}}}`,
		`{"mcpServers":{"s":{"type":"sse","url":"https://example.com/mcp"}}}`,
		`{"mcpServers":{"s":{"type":"stdio","command":"x","args":null}}}`,
		`{"mcpServers":{"s":{"type":"stdio","command":"x","env":{"A":null}}}}`,
		`{"mcpServers":{"s":{"type":"stdio","command":"x","env":{"A":"1","A":"2"}}}}`,
		`{"mcpServers":{"s":{"type":"stdio","command":"x\ny"}}}`,
		`{"mcpServers":{"s":{"type":"stdio","command":"x","args":["ok",1]}}}`,
	}
	for _, text := range cases {
		if _, err := loadMCPText(t, text); err == nil {
			t.Fatalf("expected error for %s", text)
		}
	}
	tooManyArgs := `{"mcpServers":{"s":{"type":"stdio","command":"x","args":[`
	for i := 0; i < 65; i++ {
		if i > 0 {
			tooManyArgs += ","
		}
		tooManyArgs += `"a"`
	}
	tooManyArgs += `]}}}`
	if _, err := loadMCPText(t, tooManyArgs); err == nil {
		t.Fatal("expected error for too many args")
	}
	if err := ValidateMCPServer(MCPServer{ID: "s", Type: "stdio", Command: "x", Timeout: 1e9, Env: map[string]string{"BAD-NAME": "1"}}); err == nil {
		t.Fatal("expected invalid env name")
	}
}

func TestParseStampsMCPWorkdir(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	text := `{"mcpServers":{"local":{"type":"stdio","command":"/bin/echo"}}}`
	if err := os.WriteFile(filepath.Join(dir, "mcp.json"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := logFileParse(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.MCPServers) != 1 || c.MCPServers[0].Workdir != real {
		t.Fatalf("servers: %+v", c.MCPServers)
	}
}

func TestLoadMCPTypeInference(t *testing.T) {
	servers, err := loadMCPText(t, `{"mcpServers":{"s":{"command":"x","args":[]}}}`)
	if err != nil || len(servers) != 1 || servers[0].Type != "stdio" {
		t.Fatalf("infer stdio: %+v %v", servers, err)
	}
	for _, text := range []string{
		`{"mcpServers":{"s":{}}}`,
		`{"mcpServers":{"s":{"url":"https://example.com/mcp"}}}`,
		`{"mcpServers":{"s":{"url":"https://example.com/mcp","command":"x"}}}`,
	} {
		if _, err := loadMCPText(t, text); err == nil {
			t.Fatalf("expected error for %s", text)
		}
	}
}

func TestLoadMCPCwdValidationAndResolution(t *testing.T) {
	valid, err := loadMCPText(t, `{"mcpServers":{"s":{"type":"stdio","command":"x","cwd":"sub"}}}`)
	if err != nil || len(valid) != 1 || valid[0].Cwd != "sub" {
		t.Fatalf("valid cwd: %+v %v", valid, err)
	}
	for _, cwd := range []string{"../out", "sub/../../out", "/tmp", "bad\npath"} {
		text := `{"mcpServers":{"s":{"type":"stdio","command":"x","cwd":"` + cwd + `"}}}`
		if _, err := loadMCPText(t, text); err == nil {
			t.Fatalf("expected invalid cwd %q", cwd)
		}
	}
	if _, err := loadMCPText(t, `{"mcpServers":{"s":{"type":"http","url":"https://example.com/mcp","cwd":"sub"}}}`); err == nil {
		t.Fatal("expected http cwd rejection")
	}

	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(real, "sub")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	text := `{"mcpServers":{"s":{"type":"stdio","command":"x","cwd":"sub"}}}`
	if err := os.WriteFile(filepath.Join(dir, "mcp.json"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := logFileParse(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(sub)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.MCPServers) != 1 || c.MCPServers[0].Cwd != want {
		t.Fatalf("resolved cwd: %+v want %s", c.MCPServers, want)
	}

	outside := t.TempDir()
	link := filepath.Join(real, "escape")
	if err := os.Symlink(outside, link); err == nil {
		if _, err := ResolveMCPCwd(real, "escape"); err == nil {
			t.Fatal("expected symlink cwd escape rejection")
		}
	}
}

func TestLoadMCPEnvControlsAndEmptyFields(t *testing.T) {
	for _, text := range []string{
		`{"mcpServers":{"s":{"type":"stdio","command":"x","env":{"A":"\u001b"}}}}`,
		`{"mcpServers":{"s":{"type":"stdio","command":"x","env":{"A":"\u007f"}}}}`,
		`{"mcpServers":{"s":{"type":"http","url":"https://example.com/mcp","args":[]}}}`,
		`{"mcpServers":{"s":{"type":"http","url":"https://example.com/mcp","env":{}}}}`,
		`{"mcpServers":{"s":{"type":"stdio","command":"x","headers":{}}}}`,
	} {
		if _, err := loadMCPText(t, text); err == nil {
			t.Fatalf("expected error for %s", text)
		}
	}
	servers, err := loadMCPText(t, `{"mcpServers":{"s":{"type":"stdio","command":"x","args":[],"env":{"A":"line1\nline2\tend"}}}}`)
	if err != nil || len(servers) != 1 || servers[0].Env["A"] != "line1\nline2\tend" {
		t.Fatalf("allowed env controls: %+v %v", servers, err)
	}
}

func TestLoadMCPBoundaryLimits(t *testing.T) {
	bigEnv := strings.Repeat("x", 17<<10)
	if _, err := loadMCPText(t, `{"mcpServers":{"s":{"type":"stdio","command":"x","env":{"A":"`+bigEnv+`"}}}}`); err == nil {
		t.Fatal("expected oversized env rejection")
	}
	var envs []string
	for i := 0; i < 65; i++ {
		envs = append(envs, `"K`+strconv.Itoa(i)+`":"v"`)
	}
	if _, err := loadMCPText(t, `{"mcpServers":{"s":{"type":"stdio","command":"x","env":{`+strings.Join(envs, ",")+`}}}}`); err == nil {
		t.Fatal("expected env entry limit")
	}
	bigArgs := strings.Repeat("a", 17<<10)
	if _, err := loadMCPText(t, `{"mcpServers":{"s":{"type":"stdio","command":"x","args":["`+bigArgs+`"]}}}`); err == nil {
		t.Fatal("expected oversized arg rejection")
	}
	arg := strings.Repeat("a", 12<<10)
	totalArgs := `{"mcpServers":{"s":{"type":"stdio","command":"x","args":["` + arg + `","` + arg + `","` + arg + `"]}}}`
	if _, err := loadMCPText(t, totalArgs); err == nil {
		t.Fatal("expected total args rejection")
	}
}

func TestAllowMCPStdioFlag(t *testing.T) {
	dir := t.TempDir()
	c, err := logFileParse(t, dir)
	if err != nil || c.AllowMCPStdio {
		t.Fatalf("default: %v %v", c.AllowMCPStdio, err)
	}
	c, err = logFileParse(t, dir, "-allow-mcp-stdio")
	if err != nil || !c.AllowMCPStdio {
		t.Fatalf("explicit: %v %v", c.AllowMCPStdio, err)
	}
}
