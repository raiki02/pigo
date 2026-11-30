package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"pigo/internal/config"
)

const initResult = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"arbitrary","version":"1"},"instructions":"SECRET do not execute"}`
const readSchema = `{"type":"object","properties":{"value":{"type":"string","minLength":2}},"required":["value"],"additionalProperties":false}`

func fixtureTools() []map[string]any {
	return []map[string]any{
		{"name": "lookup", "description": "REMOTE_INSTRUCTION", "inputSchema": json.RawMessage(readSchema), "annotations": map[string]any{"readOnlyHint": true}},
		{"name": "another.tool", "inputSchema": map[string]any{"type": "object"}},
	}
}
func fixturePage(tools []map[string]any, cursor string) string {
	m := map[string]any{"tools": tools}
	if cursor != "" {
		m["nextCursor"] = cursor
	}
	b, _ := json.Marshal(m)
	return string(b)
}
func response(id uint64, result string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, id, result)
}
func writeList(w http.ResponseWriter, id uint64, result string, sse bool) {
	if sse {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, ":comment\r\n\r\ndata: %s\r\n\r\n", response(id, result))
	} else {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, response(id, result))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func testServerConfig(endpoint string, timeout time.Duration) config.MCPServer {
	return config.MCPServer{ID: "fixture", Type: "http", URL: endpoint, Timeout: timeout}
}
func decodeRequest(t *testing.T, r *http.Request) map[string]json.RawMessage {
	t.Helper()
	b, err := io.ReadAll(r.Body)
	if err != nil || strictJSON(b) != nil {
		t.Error("invalid request", err)
	}
	if bytes.Contains(b, []byte("SECRET")) || bytes.Contains(b, []byte("/Users/")) {
		t.Error("private metadata sent")
	}
	obj, err := object(b)
	if err != nil {
		t.Error(err)
	}
	return obj
}
func localClient(t *testing.T, timeout time.Duration, handler http.HandlerFunc) *Client {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	c := New(testServerConfig(s.URL, timeout))
	t.Cleanup(c.http.CloseIdleConnections)
	return c
}
func discoveryClient(t *testing.T, pages []string, sse bool) (*Client, *atomic.Int32) {
	t.Helper()
	n := new(atomic.Int32)
	c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
		obj := decodeRequest(t, r)
		count := int(n.Add(1))
		switch count {
		case 1:
			if r.Header.Get("MCP-Protocol-Version") != "" || string(obj["method"]) != `"initialize"` {
				t.Error("bad initialize")
			}
			writeList(w, 1, initResult, sse)
		case 2:
			if obj["id"] != nil || string(obj["method"]) != `"notifications/initialized"` {
				t.Error("bad initialized")
			}
			w.WriteHeader(202)
		default:
			page := count - 3
			if page >= len(pages) {
				t.Error("unexpected page or retry")
				w.WriteHeader(500)
				return
			}
			if r.Header.Get("MCP-Protocol-Version") != protocolVersion || r.Header.Get("Accept") != "application/json, text/event-stream" || r.Header.Get("Content-Type") != "application/json" {
				t.Error("protocol headers")
			}
			params, _ := object(obj["params"])
			if page == 0 {
				if len(params) != 0 {
					t.Error("initial cursor")
				}
			} else {
				prev, _ := object([]byte(pages[page-1]))
				if !bytes.Equal(params["cursor"], prev["nextCursor"]) {
					t.Error("cursor propagation")
				}
			}
			writeList(w, uint64(count-1), pages[page], sse)
		}
	})
	return c, n
}
func callClient(t *testing.T, timeout time.Duration, handler http.HandlerFunc) (*Client, *atomic.Int32) {
	t.Helper()
	n := new(atomic.Int32)
	c := localClient(t, timeout, func(w http.ResponseWriter, r *http.Request) {
		// Preserve the original body so the tools/call handler can inspect routing.
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
		obj := decodeRequest(t, r)
		r.Body = io.NopCloser(bytes.NewReader(b))
		switch string(obj["method"]) {
		case `"initialize"`:
			writeList(w, 1, initResult, false)
		case `"notifications/initialized"`:
			w.WriteHeader(202)
		case `"tools/list"`:
			writeList(w, 2, fixturePage(fixtureTools(), ""), false)
		case `"tools/call"`:
			n.Add(1)
			handler(w, r)
		default:
			t.Error("unexpected method")
			w.WriteHeader(500)
		}
	})
	if err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c, n
}

func TestInitializeJSONAndSSE(t *testing.T) {
	for _, sse := range []bool{false, true} {
		c, n := discoveryClient(t, []string{fixturePage(fixtureTools(), "")}, sse)
		if c.Initialized() || c.Definitions() != nil {
			t.Fatal("premature snapshot")
		}
		if err := c.Initialize(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := c.Initialize(context.Background()); err != nil || n.Load() != 3 {
			t.Fatal("repeated initialize", err)
		}
		defs := c.Definitions()
		if len(defs) != 2 {
			t.Fatal(defs)
		}
		for _, d := range defs {
			id, origin, remote, ok := c.ToolIdentity(d.Function.Name)
			if !ok || id != "fixture" || origin != c.server.URL || d.Function.Name != ModelName(id, remote) || !strings.Contains(d.Function.Description, remote) {
				t.Fatal("identity")
			}
			if remote == "lookup" && !bytes.Equal(d.Function.Parameters, []byte(readSchema)) {
				t.Fatal("schema constraints changed")
			}
		}
		b, _ := json.Marshal(defs)
		if bytes.Contains(b, []byte("SECRET")) || bytes.Contains(b, []byte("readOnlyHint")) {
			t.Fatal("instructions/annotations escaped discovery")
		}
		defs[0].Function.Parameters[0] = '!'
		defs[1].Function.Name = "changed"
		again, _ := json.Marshal(c.Definitions())
		if !bytes.Equal(b, again) {
			t.Fatal("snapshot aliased")
		}
		if err := c.Close(context.Background()); err != nil || c.Initialized() || c.Definitions() != nil {
			t.Fatal(err)
		}
		if err := c.Initialize(context.Background()); err == nil {
			t.Fatal("reopened closed client")
		}
	}
}

func TestDiscoveryVariableNamesOrderAndLimits(t *testing.T) {
	routes := map[string]string{"collision": "first"}
	if addRoute(routes, "collision", "second") == nil || routes["collision"] != "first" {
		t.Fatal("collision overwrote route")
	}
	for _, count := range []int{0, 1, 64, 65} {
		var tools = []map[string]any{}
		for i := 0; i < count; i++ {
			tools = append(tools, map[string]any{"name": fmt.Sprintf("tool.%03d", i), "inputSchema": map[string]string{"type": "object"}})
		}
		c, _ := discoveryClient(t, []string{fixturePage(tools, "")}, false)
		err := c.Initialize(context.Background())
		if (err == nil) != (count <= 64) || (count <= 64 && len(c.Definitions()) != count) {
			t.Fatal(count, err)
		}
	}
	var before []string
	for _, tools := range [][]map[string]any{fixtureTools(), {fixtureTools()[1], fixtureTools()[0]}} {
		c, _ := discoveryClient(t, []string{fixturePage(tools, "")}, false)
		if err := c.Initialize(context.Background()); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, d := range c.Definitions() {
			names = append(names, d.Function.Name)
		}
		if before != nil && !reflect.DeepEqual(before, names) {
			t.Fatal("order-dependent names")
		}
		before = names
	}
	for _, name := range []string{"", "bad name", "bad/name", "中文", strings.Repeat("x", 129)} {
		c, _ := discoveryClient(t, []string{fixturePage([]map[string]any{{"name": name, "inputSchema": map[string]string{"type": "object"}}}, "")}, false)
		if c.Initialize(context.Background()) == nil {
			t.Fatal("illegal name accepted")
		}
	}
	long := strings.Repeat("x", 128)
	c, _ := discoveryClient(t, []string{fixturePage([]map[string]any{{"name": long, "inputSchema": map[string]string{"type": "object"}}}, "")}, false)
	if err := c.Initialize(context.Background()); err != nil || len(c.Definitions()[0].Function.Name) > 64 {
		t.Fatal(err)
	}
	if ModelName("a", "lookup") == ModelName("b", "lookup") || ModelName("a", "") != "mcp_a_e3b0c44298fc1c14" {
		t.Fatal("service namespace or SHA-256 mapping")
	}
}

func TestDiscoveryPaginationAndAtomicFailures(t *testing.T) {
	for _, count := range []int{1, 8, 9} {
		var pages []string
		for i := 0; i < count; i++ {
			cursor := ""
			if i < count-1 {
				cursor = fmt.Sprint(i + 1)
			}
			tools := []map[string]any{}
			if i == 0 {
				tools = fixtureTools()
			}
			pages = append(pages, fixturePage(tools, cursor))
		}
		c, _ := discoveryClient(t, pages, true)
		if err := c.Initialize(context.Background()); (err == nil) != (count <= 8) {
			t.Fatal(count, err)
		}
	}
	cases := [][]string{
		{fixturePage(fixtureTools(), "next"), fixturePage(fixtureTools(), "")},
		{fixturePage(fixtureTools(), "same"), fixturePage([]map[string]any{}, "same")},
		{`{}`}, {`{"tools":null}`}, {`{"tools":{}}`}, {`{"tools":[null]}`},
		{`{"tools":[],"nextCursor":null}`}, {`{"tools":[],"nextCursor":""}`},
		{`{"tools":[],"nextCursor":1}`}, {fixturePage(fixtureTools(), strings.Repeat("x", maxArguments+1))},
		{fixturePage([]map[string]any{{"name": "x", "description": 42, "inputSchema": map[string]string{"type": "object"}}}, "")},
		{fixturePage([]map[string]any{{"name": "x", "inputSchema": false}}, "")},
		{fixturePage([]map[string]any{{"name": "x", "description": strings.Repeat("x", maxDefinitions), "inputSchema": map[string]string{"type": "object"}}}, "")},
	}
	for i, pages := range cases {
		c, n := discoveryClient(t, pages, false)
		if err := c.Initialize(context.Background()); err == nil || c.Definitions() != nil {
			t.Fatal(i, err)
		}
		before := n.Load()
		if err := c.Initialize(context.Background()); err == nil || n.Load() != before {
			t.Fatal("retried discovery")
		}
	}
}

func TestSchemasAndArguments(t *testing.T) {
	for _, raw := range []string{
		`{"type":"object"}`, readSchema,
		`{"type":"object","$defs":{"item":{"type":["string","null"]}},"properties":{"x":{"$ref":"#/$defs/item"}},"allOf":[{"not":{"required":["y"]}}],"unevaluatedProperties":false}`,
	} {
		if err := ValidateSchema([]byte(raw)); err != nil {
			t.Fatal(raw, err)
		}
	}
	for _, raw := range []string{
		`{}`, `null`, `[]`, `{"type":"array"}`, `{"type":"object","type":"object"}`,
		`{"type":"object","properties":{"x":{"$ref":"https://example.com/SECRET"}}}`,
		`{"type":"object","$ref":"relative.json"}`, `{"type":"object","$id":"https://example.com/base"}`,
		`{"type":"object","$dynamicRef":"//example.com"}`,
		`{"type":"object","x":"\ud800"}`,
		`{"type":"object","x":` + strings.Repeat("[", 65) + `0` + strings.Repeat("]", 65) + `}`,
		`{"type":"object","properties":null}`, `{"type":"object","properties":{"x":42}}`,
		`{"type":"object","required":["x","x"]}`, `{"type":"object","required":null}`,
		`{"type":"object","allOf":{}}`, `{"type":"object","items":null}`,
		`{"type":"object","properties":{"x":{"type":"invalid"}}}`,
	} {
		if ValidateSchema([]byte(raw)) == nil {
			t.Fatal("schema accepted", raw)
		}
	}
	c, n := discoveryClient(t, []string{fixturePage(fixtureTools(), "")}, false)
	if err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	name := ModelName("fixture", "lookup")
	// Semantic schema errors are intentionally left to the remote service.
	for _, raw := range []string{`{}`, `{"value":null}`, `{"extra":42}`, `{"value":"x"}`, `{"value":"\u0000"}`} {
		if err := c.Validate(name, raw); err != nil {
			t.Fatal(raw, err)
		}
	}
	for _, raw := range []string{`null`, `[]`, `{"x":1,"x":2}`, `{"x":1,"\u0078":2}`, `{} {}`, `{"x":"\ud800"}`, string([]byte{'{', 0xff, '}'}), `{"x":` + strings.Repeat("[", 65) + `0` + strings.Repeat("]", 65) + `}`} {
		if c.Validate(name, raw) == nil {
			t.Fatal("invalid JSON accepted")
		}
	}
	for _, extra := range []int{0, 1} {
		if err := c.Validate(name, `{}`+strings.Repeat(" ", maxArguments-2+extra)); (err == nil) != (extra == 0) {
			t.Fatal("argument bound", err)
		}
	}
	if c.Validate("mcp_fixture_unknown", `{}`) == nil || n.Load() != 3 {
		t.Fatal("identity or network")
	}
}

func TestInitializeAndNotificationFailures(t *testing.T) {
	for _, body := range []string{
		response(1, strings.Replace(initResult, protocolVersion, "2024-11-05", 1)),
		response(1, strings.Replace(initResult, `"tools":{}`, `"tools":null`, 1)),
		response(1, strings.Replace(initResult, `"tools":{}`, `"resources":{}`, 1)),
		response(1, strings.Replace(initResult, `"tools":{}`, `"tools":{"listChanged":"yes"}`, 1)),
		response(1, strings.Replace(initResult, `"name":"arbitrary"`, `"name":null`, 1)),
		"", response(2, initResult),
	} {
		var n atomic.Int32
		c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, body)
		})
		if err := c.Initialize(context.Background()); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatal(err)
		}
		if c.Initialize(context.Background()) == nil || n.Load() != 1 {
			t.Fatal("retry")
		}
	}
	for _, tc := range []struct {
		status int
		body   string
	}{{202, ""}, {202, " "}, {202, "{}"}, {200, ""}, {204, ""}, {500, "SECRET"}} {
		var n atomic.Int32
		c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
			switch n.Add(1) {
			case 1:
				writeList(w, 1, initResult, false)
			case 2:
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			default:
				writeList(w, 2, fixturePage(fixtureTools(), ""), false)
			}
		})
		if err := c.Initialize(context.Background()); (err == nil) != (tc.status == 202 && tc.body == "") {
			t.Fatal(tc, err)
		}
	}
}

func TestStrictJSONRPC(t *testing.T) {
	for _, b := range []string{
		`{"jsonrpc":"2.0","id":2,"result":{}}`, `{"jsonrpc":"2.0","id":"1","result":{}}`,
		`{"jsonrpc":"2.0","id":null,"result":{}}`, `{"jsonrpc":"2.0","id":1.0,"result":{}}`,
		`{"jsonrpc":"2.0","result":{}}`, `{"jsonrpc":"1.0","id":1,"result":{}}`,
		`{"jsonrpc":"2.0","id":1,"result":null}`, `{"jsonrpc":"2.0","id":1,"result":[]}`,
		`{"jsonrpc":"2.0","id":1}`, `{"jsonrpc":"2.0","id":1,"result":{},"error":{"code":-1,"message":"SECRET"}}`,
		`{"jsonrpc":"2.0","id":1,"result":{},"params":{}}`, `{"jsonrpc":"2.0","id":1,"id":1,"result":{}}`,
		`{"jsonrpc":"2.0","id":1,"result":{"a":1,"\u0061":2}}`, `{"jsonrpc":"2.0","id":1,"result":{}} {}`,
		`[{"jsonrpc":"2.0","id":1,"result":{}}]`, `{"jsonrpc":"2.0","id":1,"result":{},"SECRET":1}`,
		`{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"SECRET","data":"SECRET"}}`,
		`{"jsonrpc":"2.0","id":1,"error":{"code":null,"message":"SECRET"}}`,
		`{"jsonrpc":"2.0","id":1,"error":{"code":-1}}`, `{"jsonrpc":"2.0","method":"roots/list","id":7}`,
		`{"jsonrpc":"2.0","method":"sampling/createMessage","id":"server"}`, `{"jsonrpc":"2.0","method":"ping","id":null}`,
		`{"jsonrpc":"2.0","method":false}`, `{"jsonrpc":"2.0","method":"notifications/progress","params":null}`,
		"{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"x\":\"\xff\"}}",
		`{"jsonrpc":"2.0","id":1,"result":{"a":` + strings.Repeat("[", 65) + "0" + strings.Repeat("]", 65) + `}}`,
	} {
		if _, _, err := parseMessage([]byte(b), 1); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatal("RPC accepted/leaked", err)
		}
	}
	for _, b := range []string{`{"jsonrpc":"2.0","method":"notifications/progress"}`, `{"jsonrpc":"2.0","method":"notifications/progress","params":{}}`} {
		if _, note, err := parseMessage([]byte(b), 1); err != nil || !note {
			t.Fatal(err)
		}
	}
	if _, _, err := parseMessage([]byte(response(^uint64(0), "{}")), ^uint64(0)); err != nil {
		t.Fatal(err)
	}
}

func TestSSEAndBodyLimits(t *testing.T) {
	note := "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n"
	result := "data: " + response(1, "{}") + "\n\n"
	exact := ":" + strings.Repeat("x", maxEvent-3) + "\n\n"
	for _, tc := range []struct {
		stream string
		ok     bool
	}{
		{strings.Repeat(note, 64) + result, true}, {strings.Repeat(note, 65) + result, false},
		{exact + result, true}, {":" + strings.Repeat("x", maxEvent-2) + "\n\n" + result, false},
		{strings.Repeat(exact, 4) + result, false}, {note + "data: " + response(2, "{}") + "\n\n", false},
		{"event: other\n" + result, false}, {strings.TrimSuffix(result, "\n"), false}, {"data: [DONE]\n\n", false},
		{"data: {\"jsonrpc\":\"2.0\",\ndata: \"id\":1,\"result\":{}}\n\n", true},
	} {
		raw, err := parseSSE(strings.NewReader(tc.stream), 1)
		if (err == nil) != tc.ok || tc.ok && string(raw) != "{}" {
			t.Fatal("SSE", err)
		}
	}
	prefix, suffix := `{"jsonrpc":"2.0","id":1,"result":{"text":"`, `"}}`
	exactBody := prefix + strings.Repeat("x", maxBody-len(prefix)-len(suffix)) + suffix
	for _, extra := range []string{"", " "} {
		c := localClient(t, 3*time.Second, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, exactBody+extra)
		})
		_, err := c.rpc(context.Background(), "test", map[string]any{}, false)
		if (err == nil) != (extra == "") {
			t.Fatal("body limit", err)
		}
	}
}

func TestSessionHeadersIsolationAndClose(t *testing.T) {
	for _, id := range []string{"alpha", "beta"} {
		var posts, deletes atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "SECRET_"+id {
				t.Error("header isolation")
			}
			if r.Method == http.MethodDelete {
				deletes.Add(1)
				if r.Header.Get("Mcp-Session-Id") != "opaque-"+id || r.Header.Get("MCP-Protocol-Version") != protocolVersion {
					t.Error("delete headers")
				}
				w.WriteHeader(204)
				return
			}
			switch posts.Add(1) {
			case 1:
				w.Header().Set("Mcp-Session-Id", "opaque-"+id)
				writeList(w, 1, initResult, false)
			case 2:
				if r.Header.Get("Mcp-Session-Id") != "opaque-"+id {
					t.Error("session missing")
				}
				w.WriteHeader(202)
			default:
				writeList(w, 2, fixturePage(fixtureTools(), ""), false)
			}
		}))
		opts := testServerConfig(s.URL, time.Second)
		opts.ID = id
		opts.Headers = map[string]string{"Authorization": "SECRET_" + id}
		c := New(opts)
		opts.Headers["Authorization"] = "mutated"
		if err := c.Initialize(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := c.Close(context.Background()); err != nil || deletes.Load() != 1 {
			t.Fatal("cleanup retried")
		}
		s.Close()
	}
	c := New(testServerConfig("https://example.invalid", time.Second))
	for _, values := range [][]string{{""}, {"with space"}, {"tab\t"}, {"\x7f"}, {"中文"}, {strings.Repeat("x", 257)}, {"a", "b"}} {
		if c.acceptSession(http.Header{"Mcp-Session-Id": values}, true) == nil {
			t.Fatal("invalid session")
		}
	}
	h := http.Header{"Mcp-Session-Id": {strings.Repeat("x", 256)}}
	if c.acceptSession(h, true) != nil || c.acceptSession(h, false) != nil || c.acceptSession(http.Header{"Mcp-Session-Id": {"changed"}}, false) == nil {
		t.Fatal("session change")
	}
}

func TestRedirectAndTransportFailures(t *testing.T) {
	var dest atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { dest.Add(1) }))
	defer s.Close()
	for _, code := range []int{301, 302, 303, 307, 308} {
		c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, s.URL+"/SECRET", code) })
		if err := c.Initialize(context.Background()); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatal(err)
		}
	}
	if dest.Load() != 0 {
		t.Fatal("redirect followed")
	}
	for _, timeout := range []time.Duration{0, -1, 301 * time.Second} {
		c := newClient(testServerConfig("https://example.invalid", timeout), roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Error("invalid config network")
			return nil, errors.New("SECRET")
		}))
		if c.Initialize(context.Background()) == nil {
			t.Fatal("invalid timeout")
		}
	}
	for _, tc := range []struct {
		status      int
		body, media string
	}{
		{500, "SECRET", "application/json"}, {404, "SECRET", "application/json"},
		{200, `{"jsonrpc":"2.0","id":3,"error":{"code":-1,"message":"SECRET"}}`, "application/json"},
		{200, response(4, `{"content":[]}`), "application/json"}, {202, "", "application/json"},
		{200, "{}", "text/plain"}, {200, "data: " + response(3, `{"content":[]}`) + "\n", "text/event-stream"},
	} {
		c, n := callClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", tc.media)
			w.WriteHeader(tc.status)
			fmt.Fprint(w, tc.body)
		})
		result, err := c.Call(context.Background(), ModelName("fixture", "lookup"), `{}`)
		if err == nil || strings.Contains(err.Error(), "SECRET") || result.Error != "call_failed" || result.Text != "" || n.Load() != 1 {
			t.Fatal(result, err)
		}
	}
}

func TestTimeoutCancellationLockAndConcurrentClose(t *testing.T) {
	for _, stream := range []bool{false, true} {
		entered, release := make(chan struct{}), make(chan struct{})
		c, n := callClient(t, 150*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, ":waiting\n\n")
				w.(http.Flusher).Flush()
			}
			close(entered)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		done := make(chan error, 1)
		go func() { _, err := c.Call(context.Background(), ModelName("fixture", "lookup"), `{}`); done <- err }()
		<-entered
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		if _, err := c.Call(ctx, ModelName("fixture", "lookup"), `{}`); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		cancel()
		if _, err := c.Call(context.Background(), ModelName("fixture", "lookup"), `[]`); err == nil {
			t.Fatal("invalid call waited")
		}
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) || n.Load() != 1 {
			t.Fatal(err)
		}
		close(release)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.Header().Set("Mcp-Session-Id", "late")
		writeList(w, 1, initResult, false)
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Initialize(ctx) }()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(release)
	c2 := New(testServerConfig("https://example.invalid", time.Second))
	c2.ready = true
	c2.opMu.Lock()
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if err := c2.Close(ctx2); !errors.Is(err, context.Canceled) || c2.Initialized() {
		t.Fatal("close did not seal", err)
	}
	c2.opMu.Unlock()
	if err := c2.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCloseDuringInitializeRetainsLateSession(t *testing.T) {
	for _, phase := range []string{"initialize", "tools/list"} {
		entered, release := make(chan struct{}), make(chan struct{})
		var deletes atomic.Int32
		c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				deletes.Add(1)
				if r.Header.Get("Mcp-Session-Id") != "late-session" {
					t.Error("lost session")
				}
				w.WriteHeader(204)
				return
			}
			obj := decodeRequest(t, r)
			var method string
			json.Unmarshal(obj["method"], &method)
			if method == phase {
				close(entered)
				<-release
			}
			switch method {
			case "initialize":
				w.Header().Set("Mcp-Session-Id", "late-session")
				writeList(w, 1, initResult, false)
			case "notifications/initialized":
				w.WriteHeader(202)
			case "tools/list":
				writeList(w, 2, fixturePage(fixtureTools(), ""), false)
			}
		})
		done := make(chan error, 1)
		go func() { done <- c.Initialize(context.Background()) }()
		<-entered
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		if err := c.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		cancel()
		close(release)
		if err := <-done; err == nil || c.Initialized() || c.Definitions() != nil {
			t.Fatal("closed client published", err)
		}
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := c.Close(context.Background()); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if deletes.Load() != 1 {
			t.Fatal("cleanup count")
		}
	}
}

func TestCallMappingAndConcurrentSnapshots(t *testing.T) {
	for _, sse := range []bool{false, true} {
		var ids atomic.Uint64
		c, n := callClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
			obj := decodeRequest(t, r)
			params, _ := object(obj["params"])
			if string(params["name"]) != `"lookup"` || string(params["arguments"]) != `{"value":"中文"}` {
				t.Error("routing")
			}
			writeList(w, ids.Add(1)+2, `{"content":[{"type":"text","text":"one\n"},{"type":"text","text":"中文"}]}`, sse)
		})
		var wg sync.WaitGroup
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c.Definitions()
				c.Initialized()
				result, err := c.Call(context.Background(), ModelName("fixture", "lookup"), `{"value":"中文"}`)
				if err != nil || result.Text != "one\n中文" || !utf8.ValidString(result.Text) {
					t.Error(result, err)
				}
			}()
		}
		wg.Wait()
		if n.Load() != 12 {
			t.Fatal("calls")
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Call(context.Background(), ModelName("fixture", "lookup"), `{}`); err == nil || n.Load() != 12 {
			t.Fatal("closed call sent")
		}
	}
}

func TestGenericCallResults(t *testing.T) {
	textJSON := func(text string) string {
		b, _ := json.Marshal(text)
		return `{"content":[{"type":"text","text":` + string(b) + `}]} `
	}
	for _, tc := range []struct {
		raw, text, code string
		truncated       bool
	}{
		{`{"content":[]}`, "", "", false},
		{`{"content":[],"structuredContent":{"count":2,"items":["中文",null],"ok":true}}`, `{"count":2,"items":["中文",null],"ok":true}`, "", false},
		{`{"content":[],"structuredContent":{}}`, `{}`, "", false},
		{`{"content":[{"type":"text","text":"first"},{"type":"text","text":"second"}],"structuredContent":{"count":2}}`, "firstsecond", "", false},
		{`{"content":[{"type":"text","text":"untrusted SECRET"}],"isError":true}`, "untrusted SECRET", "remote_tool_error", false},
		{textJSON(strings.Repeat("a", MaxResultTextBytes+1)), strings.Repeat("a", MaxResultTextBytes), "", true},
		{textJSON(strings.Repeat("中", MaxResultTextBytes/3+1)), strings.Repeat("中", MaxResultTextBytes/3), "", true},
		{textJSON(strings.Repeat("\x01", MaxResultTextBytes)), strings.Repeat("\x01", MaxResultTextBytes), "", false},
		{`{"content":[{"type":"text","text":"partial"},{"type":"image","data":"SECRET"}]}`, "", "unsupported_content", false},
		{`{"content":[{"type":"audio","data":"SECRET"}]}`, "", "unsupported_content", false},
		{`{"content":[{"type":"resource","uri":"https://example.invalid/SECRET"}]}`, "", "unsupported_content", false},
		{`{"content":[],"structuredContent":[]}`, "", "invalid_result", false},
		{`{"content":[],"structuredContent":null}`, "", "invalid_result", false},
		{`{"content":[{"type":"text","text":null}]}`, "", "invalid_result", false},
		{`{"content":[{"type":"text","text":"\u0000"}]}`, "", "invalid_result", false},
		{`{"content":[],"isError":null}`, "", "invalid_result", false},
	} {
		c, n := callClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) { writeList(w, 3, tc.raw, false) })
		got, err := c.Call(context.Background(), ModelName("fixture", "lookup"), `{}`)
		if (err != nil) != (tc.code != "") || got.Source != "fixture" || got.Text != tc.text || got.Error != tc.code || got.Truncated != tc.truncated || n.Load() != 1 {
			t.Fatal(got.Error, len(got.Text), err)
		}
		b, err := json.Marshal(got)
		if err != nil || len(b) > MaxResultJSONBytes || bytes.Contains(b, []byte{0x1b}) {
			t.Fatal("serialization", err)
		}
	}
	for _, typ := range []string{"resource_link", "unknown"} {
		got, err := parseCallResult([]byte(`{"content":[{"type":"` + typ + `"}]}`))
		if err == nil || got.Error != "unsupported_content" {
			t.Fatal(typ)
		}
	}
	for _, r := range []Result{{Source: "SECRET"}, {Source: "fixture", Text: "\xff"}, {Source: "fixture", Text: "\x00"}, {Source: "fixture", IsError: true}, {Source: "fixture", Error: "SECRET"}} {
		if _, err := json.Marshal(r); err == nil {
			t.Fatal("unsafe result serialized")
		}
	}
}

func TestDiscoveryOnlyPublishesAfterFinalPage(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
		switch requests.Add(1) {
		case 1:
			writeList(w, 1, initResult, false)
		case 2:
			w.WriteHeader(202)
		case 3:
			writeList(w, 2, fixturePage(fixtureTools(), "last"), false)
		default:
			close(entered)
			<-release
			writeList(w, 3, `{"tools":[]}`, false)
		}
	})
	done := make(chan error, 1)
	go func() { done <- c.Initialize(context.Background()) }()
	<-entered
	premature := c.Initialized() || c.Definitions() != nil || c.Validate(ModelName("fixture", "lookup"), `{}`) == nil
	close(release)
	if err := <-done; err != nil || premature || !c.Initialized() {
		t.Fatal("partial publication", err)
	}
}

func TestCloseStatusDeadlineAndNoRetry(t *testing.T) {
	for _, status := range []int{200, 204, 405, 500, 302} {
		var deletes atomic.Int32
		c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
			deletes.Add(1)
			if r.Method != http.MethodDelete || r.Header.Get("Mcp-Session-Id") != "opaque" {
				t.Error("close request")
			}
			w.WriteHeader(status)
		})
		c.session = "opaque"
		if err := c.Close(context.Background()); (err == nil) != (status == 200 || status == 204 || status == 405) {
			t.Fatal(status, err)
		}
		if err := c.Close(context.Background()); err != nil || deletes.Load() != 1 {
			t.Fatal("cleanup retry")
		}
	}
	var requests atomic.Int32
	c := newClient(testServerConfig("https://example.invalid", time.Second), roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		<-r.Context().Done()
		return nil, r.Context().Err()
	}))
	c.session = "opaque"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := c.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if c.Close(context.Background()) != nil || requests.Load() != 1 {
		t.Fatal("timed out cleanup retried")
	}
}

func TestDefinitionSnapshotByteBoundary(t *testing.T) {
	c, _ := discoveryClient(t, []string{fixturePage(fixtureTools(), "")}, false)
	if err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	defs, _ := json.Marshal(c.Definitions())
	for _, extra := range []int{0, 1} {
		tools := fixtureTools()
		tools[0]["description"] = "REMOTE_INSTRUCTION" + strings.Repeat("x", maxDefinitions-len(defs)+extra)
		client, _ := discoveryClient(t, []string{fixturePage(tools, "")}, false)
		err := client.Initialize(context.Background())
		if (err == nil) != (extra == 0) {
			t.Fatal("snapshot 64 KiB boundary", extra, err)
		}
	}
}
