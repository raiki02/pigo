package config

import (
	"os"
	"path/filepath"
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
