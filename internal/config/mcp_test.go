package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMCPPaths(t *testing.T) {
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	parse := func(flags ...string) (Config, error) {
		return Parse(append([]string{"-workdir", dir}, flags...), func(k string) string {
			if k == "DEEPSEEK_API_KEY" {
				return "fake"
			}
			return ""
		})
	}
	c, err := parse()
	if err != nil || len(c.MCPServers) != 0 || c.MCPConfig != filepath.Join(dir, "mcp.json") {
		t.Fatal(c, err)
	}
	if _, err := parse("-mcp-config", filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing explicit file")
	}
	if _, err := parse("-mcp-config="); err == nil {
		t.Fatal("empty explicit path")
	}
	path := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(path, []byte(`{"mcpServers":{"z":{"type":"http","url":"https://example.com/mcp","disabled":true},"a":{"type":"http","url":"http://127.0.0.1/mcp","headers":{"Authorization":"SECRET"}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	c, err = parse()
	if err != nil || len(c.MCPServers) != 2 || c.MCPServers[0].ID != "a" || c.MCPServers[0].Timeout != time.Minute || !c.MCPServers[1].Disabled {
		t.Fatal(c, err)
	}
	cwd, _ := os.Getwd()
	relative, _ := filepath.Rel(cwd, path)
	c, err = parse("-mcp-config", relative)
	if err != nil || c.MCPConfig != path {
		t.Fatal(c.MCPConfig, err)
	}
}

func TestMCPInvalidConfig(t *testing.T) {
	valid := `{"type":"http","url":"https://example.com/mcp"}`
	cases := []string{
		`null`, `{}`, `{"mcpServers":null}`, `{"mcpServers":{},"unknown":"SECRET"}`,
		`{"mcpServers":{},"mcpServers":{}}`, `{"mcpServers":{}} {}`,
		`{"mcpServers":{"a":` + valid + `,"a":` + valid + `}}`,
		`{"mcpServers":{"Bad":` + valid + `}}`, `{"mcpServers":{"a":null}}`,
		`{"mcpServers":{"a":{"type":"http","url":"https://example.com","disabled":null}}}`,
	}
	for _, fields := range []string{
		`"type":"stdio","url":"https://example.com"`,
		`"type":"http","url":"http://example.com"`,
		`"type":"http","url":"https://SECRET@example.com"`,
		`"type":"http","url":"https://example.com?SECRET"`,
		`"type":"http","url":"https://example.com#"`,
		`"type":"http","url":"https://example.com","timeout":"0s"`,
		`"type":"http","url":"https://example.com","timeout":"301s"`,
		`"type":"http","url":"https://example.com","headers":{"X":"SECRET\r\n"}`,
		`"type":"http","url":"https://example.com","headers":{"X":"a","x":"b"}`,
		`"type":"http","url":"https://example.com","headers":{"Host":"SECRET"}`,
		`"type":"http","url":"https://example.com","headers":{"X":null}`,
		`"type":"http","url":"https://example.com","headers":{"X":"\ud800"}`,
		`"type":"http","url":"https://example.com","headers":{"Bad Name":"SECRET"}`,
		`"type":"http","url":"https://example.com","disabled":true,"timeout":"0s"`,
		`"type":"http","url":"https://example.com","unknown":"SECRET"`,
	} {
		cases = append(cases, `{"mcpServers":{"a":{`+fields+`}}}`)
	}
	cases = append(cases, string([]byte{'{', 0xff, '}'}), strings.Repeat(" ", (256<<10)+1))
	path := filepath.Join(t.TempDir(), "config.json")
	for i, raw := range cases {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadMCP(path, true)
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("case %d: %v", i, err)
		}
	}
	if _, err := LoadMCP(t.TempDir(), true); err == nil {
		t.Fatal("directory accepted")
	}
}

func TestMCPServiceLimits(t *testing.T) {
	s := MCPServer{ID: "test", Type: "http", URL: "https://example.com", Timeout: time.Second}
	for _, reserved := range []string{"Host", "Content-Length", "Connection", "Transfer-Encoding", "Content-Type", "Accept", "MCP-Protocol-Version", "Mcp-Session-Id"} {
		s.Headers = map[string]string{reserved: "SECRET"}
		if ValidateMCPServer(s) == nil {
			t.Fatal(reserved)
		}
	}
	s.Headers = map[string]string{"X": strings.Repeat("x", 16<<10)}
	if ValidateMCPServer(s) == nil {
		t.Fatal("header byte limit")
	}
	s.Headers = map[string]string{}
	for i := 0; i < 33; i++ {
		s.Headers["X-"+strings.Repeat("a", i)] = "x"
	}
	if ValidateMCPServer(s) == nil {
		t.Fatal("header count")
	}
	for _, raw := range []string{`{"mcpServers":{}}`, `{"mcpServers":{"a":{"type":"http","url":"https://example.com","disabled":true}}}`} {
		p := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(p, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadMCP(p, true); err != nil {
			t.Fatal(err)
		}
	}
	services := map[string]any{}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"} {
		services[id] = map[string]any{"type": "http", "url": "https://example.com", "disabled": true}
	}
	b, _ := json.Marshal(map[string]any{"mcpServers": services})
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMCP(p, true); err == nil {
		t.Fatal("nine services accepted")
	}
	for _, endpoint := range []string{"https://:443", "https://example.com:65536", "https://example.com:0"} {
		s.URL = endpoint
		s.Headers = nil
		if ValidateMCPServer(s) == nil {
			t.Fatal("invalid URL host/port")
		}
	}
}
