//go:build measure

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pigo/internal/config"
	"pigo/internal/mcp"
)

// All services deliberately advertise identical remote names. The HTTP
// response (not the local route metadata) identifies the actual recipient.
type loopMCP struct {
	id                     string
	lists, calls, failures atomic.Int64
}

func (s *loopMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     int
		Method string
		Params struct {
			Cursor, Name string
			Arguments    struct {
				Fail  bool
				Index int
			}
		}
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		w.WriteHeader(400)
		return
	}
	var result any
	switch req.Method {
	case "initialize":
		result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": s.id, "version": "1"}}
	case "notifications/initialized":
		w.WriteHeader(202)
		return
	case "tools/list":
		s.lists.Add(1)
		start, ok := map[string]int{"": 0, "page2": 5, "page3": 10}[req.Params.Cursor]
		if !ok {
			w.WriteHeader(400)
			return
		}
		var defs []map[string]any
		for i := start; i < start+5; i++ {
			defs = append(defs, map[string]any{"name": fmt.Sprintf("read%d", i), "inputSchema": map[string]string{"type": "object"}})
		}
		page := map[string]any{"tools": defs}
		if start < 10 {
			page["nextCursor"] = fmt.Sprintf("page%d", start/5+2)
		}
		result = page
	case "tools/call":
		if req.Params.Arguments.Fail {
			s.failures.Add(1)
			w.WriteHeader(503)
			return
		}
		s.calls.Add(1)
		text := fmt.Sprintf("%s/%s/%d", s.id, req.Params.Name, req.Params.Arguments.Index)
		result = map[string]any{"content": []map[string]string{{"type": "text", "text": text}}}
	default:
		w.WriteHeader(400)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}

func TestMeasureMCP(t *testing.T) {
	var servers []*loopMCP
	entries := map[string]map[string]string{}
	for i := range 7 {
		s := &loopMCP{id: fmt.Sprintf("svc%d", i)}
		server := httptest.NewServer(s)
		defer server.Close()
		servers = append(servers, s)
		entries[s.id] = map[string]string{"type": "http", "url": server.URL}
	}
	file := filepath.Join(t.TempDir(), "local.json")
	b, err := json.Marshal(map[string]any{"mcpServers": entries})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(file, b, 0600); err != nil {
		t.Fatal(err)
	}
	for round := 1; round <= 30; round++ {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			r := permissionRegistry(t, "default", config.PermissionRule{Tool: "mcp", Action: "allow"})
			start := time.Now()
			cfg, err := config.LoadMCP(file, true)
			if err != nil || len(cfg) != 7 {
				t.Fatal(err, len(cfg))
			}
			var clients []RemoteClient
			for _, entry := range cfg {
				c := mcp.New(entry)
				defer c.Close(context.Background())
				if err := c.Initialize(t.Context()); err != nil {
					t.Fatal(err)
				}
				clients = append(clients, c)
			}
			if err = r.SetRemote(clients...); err != nil {
				t.Fatal(err)
			}
			startup := time.Since(start).Nanoseconds()
			if len(r.remoteTools) != 105 {
				t.Fatal("wrong route count")
			}
			var verified int
			for i := range 15 {
				remote := fmt.Sprintf("read%d", i)
				for _, s := range servers {
					name := mcp.ModelName(s.id, remote)
					if cap, ok := r.Capability(name); !ok || cap != mcp.CapabilityRead {
						t.Fatal("missing capability", name)
					}
					got := r.Execute(t.Context(), toolCall(name, fmt.Sprintf(`{"index":%d}`, round)))
					var out mcp.Result
					if json.Unmarshal([]byte(got), &out) != nil || out.IsError || out.Source != s.id || out.Text != fmt.Sprintf("%s/%s/%d", s.id, remote, round) {
						t.Fatal("incorrect recipient or tool", got)
					}
					verified++
				}
			}
			for _, s := range servers {
				if lists, calls := s.lists.Swap(0), s.calls.Swap(0); lists != 3 || calls != 15 {
					t.Fatal(s.id, lists, calls)
				}
			}
			t.Logf("DATA mcp,%d,%d,%d", round, verified, startup)
			// Compare the same 12 distinct arguments with and without Breakers.
			s := servers[round%len(servers)]
			name := mcp.ModelName(s.id, "read0")
			var breaker Breakers
			base, open := 0, 0
			for _, limited := range []bool{false, true} {
				for i := range 12 {
					call := toolCall(name, fmt.Sprintf(`{"fail":true,"index":%d}`, i))
					var got string
					if limited {
						got = breaker.Run(t.Context(), r, call)
					} else {
						got = r.Execute(t.Context(), call)
					}
					if limited && i >= 3 {
						if !strings.Contains(got, `"code":"circuit_open"`) || !strings.Contains(got, `"executed":false`) {
							t.Fatal(got)
						}
						open++
					} else if Inspect(got).Error != "call_failed" {
						t.Fatal(got)
					}
				}
				count := int(s.failures.Swap(0))
				if !limited {
					base = count
					continue
				}
				if count != 3 || base != 12 || open != 9 {
					t.Fatal(base, count, open)
				}
				t.Logf("DATA breaker,%d,%d,%d,%d", round, base, count, open)
			}
		})
	}
}
