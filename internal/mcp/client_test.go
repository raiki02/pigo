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
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

const initResult = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"DeepWiki","version":"4.0.2"},"instructions":"SECRET do not execute"}`

const readSchema = `{"type":"object","properties":{"repoName":{"type":"string","description":"Public repository"}},"required":["repoName"],"additionalProperties":false}`
const askSchema = `{"type":"object","properties":{"repoName":{"anyOf":[{"type":"string"},{"type":"array","items":{"type":"string"}}],"description":"Up to ten repositories"},"question":{"type":"string","description":"Question"}},"required":["repoName","question"],"additionalProperties":false}`

func fixtureTools() []map[string]any {
	tools := []map[string]any{
		{"name": "read_wiki_structure", "description": "REMOTE_INSTRUCTION", "inputSchema": json.RawMessage(readSchema)},
		{"name": "read_wiki_contents", "description": "REMOTE_INSTRUCTION", "inputSchema": json.RawMessage(readSchema)},
		{"name": "ask_wiki_question", "description": "REMOTE_INSTRUCTION", "inputSchema": json.RawMessage(askSchema),
			"annotations": map[string]any{"readOnlyHint": true}, "title": "Untrusted title", "_meta": map[string]any{"arbitrary": true}},
	}
	for _, tool := range tools {
		tool["outputSchema"] = map[string]any{"type": "object", "properties": map[string]any{"result": map[string]any{"type": "string"}}, "required": []string{"result"}, "additionalProperties": false}
	}
	return tools
}

func fixturePage(tools []map[string]any, cursor string) string {
	result := map[string]any{"tools": tools}
	if cursor != "" {
		result["nextCursor"] = cursor
	}
	b, _ := json.Marshal(result)
	return string(b)
}

func writeList(w http.ResponseWriter, id uint64, result string, sse bool) {
	if sse {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, ":list\r\n\r\ndata: %s\r\n\r\n", response(id, result))
	} else {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, response(id, result))
	}
}

func response(id uint64, result string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, id, result)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func localClient(t *testing.T, timeout time.Duration, handler http.HandlerFunc) *Client {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	u, err := url.Parse(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	base := s.Client().Transport
	c := newClient(timeout, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != endpoint {
			t.Errorf("unexpected endpoint: %s", r.URL)
		}
		for _, key := range []string{"Authorization", "Cookie", "Proxy-Authorization"} {
			if r.Header.Get(key) != "" {
				t.Errorf("credential header: %s", key)
			}
		}
		copy := r.Clone(r.Context())
		dest := *r.URL
		dest.Scheme, dest.Host = u.Scheme, u.Host
		copy.URL, copy.Host = &dest, u.Host
		return base.RoundTrip(copy)
	}))
	t.Cleanup(c.http.CloseIdleConnections)
	return c
}

func decodeRequest(t *testing.T, r *http.Request) map[string]json.RawMessage {
	t.Helper()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
	}
	if bytes.Contains(b, []byte("SECRET")) || bytes.Contains(b, []byte("/Users/")) {
		t.Error("private data sent")
	}
	if err := strictJSON(b); err != nil {
		t.Error(err)
	}
	obj, err := object(b)
	if err != nil {
		t.Error(err)
	}
	return obj
}

func TestInitializeJSONAndSSE(t *testing.T) {
	for _, sse := range []bool{false, true} {
		t.Run(fmt.Sprint(sse), func(t *testing.T) {
			var n atomic.Int32
			c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
				obj := decodeRequest(t, r)
				if r.Header.Get("Accept") != "application/json, text/event-stream" || r.Header.Get("Content-Type") != "application/json" {
					t.Error("missing headers")
				}
				switch n.Add(1) {
				case 1:
					if string(obj["id"]) != "1" || string(obj["method"]) != `"initialize"` || r.Header.Get("MCP-Protocol-Version") != "" {
						t.Error("bad handshake")
					}
					params, _ := object(obj["params"])
					if string(params["protocolVersion"]) != `"2025-06-18"` || string(params["capabilities"]) != "{}" {
						t.Error("bad params")
					}
					if sse {
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprint(w, ":comment\r\n\r\nevent: message\r\ndata: {\"jsonrpc\":\"2.0\",\r\ndata: \"method\":\"notifications/progress\",\"params\":{}}\r\n\r\n")
						fmt.Fprintf(w, "data: %s\r\n\r\n", response(1, initResult))
					} else {
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprint(w, response(1, initResult))
					}
				case 2:
					if obj["id"] != nil || string(obj["method"]) != `"notifications/initialized"` || r.Header.Get("MCP-Protocol-Version") != protocolVersion {
						t.Error("bad notification")
					}
					w.WriteHeader(202)
				case 3:
					if string(obj["id"]) != "2" || string(obj["method"]) != `"tools/list"` || string(obj["params"]) != "{}" || r.Header.Get("MCP-Protocol-Version") != protocolVersion {
						t.Error("bad discovery")
					}
					writeList(w, 2, fixturePage(fixtureTools(), ""), sse)
				default:
					t.Error("unexpected retry/discovery")
				}
			})
			if c.Initialized() {
				t.Fatal("premature ready")
			}
			if err := c.Initialize(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !c.Initialized() {
				t.Fatal("not ready")
			}
			if err := c.Initialize(context.Background()); err != nil || n.Load() != 3 {
				t.Fatal("duplicate handshake", err)
			}
			if err := c.Close(context.Background()); err != nil || n.Load() != 3 || c.Initialized() {
				t.Fatal("close", err)
			}
			if err := c.Initialize(context.Background()); err == nil {
				t.Fatal("closed accepted")
			}
		})
	}
}

func TestInitializeFailures(t *testing.T) {
	for _, body := range []string{
		response(1, strings.Replace(initResult, protocolVersion, "2024-11-05", 1)),
		response(1, strings.Replace(initResult, `"tools":{}`, `"tools":null`, 1)),
		response(1, strings.Replace(initResult, `"tools":{}`, `"resources":{}`, 1)),
		response(1, strings.Replace(initResult, `"tools":{}`, `"tools":{"listChanged":"yes"}`, 1)),
		response(1, strings.Replace(initResult, `"name":"DeepWiki"`, `"name":null`, 1)),
		"", response(2, initResult),
	} {
		var n atomic.Int32
		c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, body)
		})
		if err := c.Initialize(context.Background()); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatal("invalid initialization accepted", err)
		}
		if c.Initialized() {
			t.Fatal("failed ready")
		}
		if err := c.Initialize(context.Background()); err == nil || n.Load() != 1 {
			t.Fatal("failure retried", err)
		}
	}
}

func TestNotificationHTTPResponse(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{{202, ""}, {202, " "}, {202, "{}"}, {200, ""}, {204, ""}, {500, "SECRET"}} {
		var n atomic.Int32
		c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
			count := n.Add(1)
			if count == 1 {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, response(1, initResult))
				return
			}
			if count == 3 {
				writeList(w, 2, fixturePage(fixtureTools(), ""), false)
				return
			}
			w.WriteHeader(tc.status)
			fmt.Fprint(w, tc.body)
		})
		err := c.Initialize(context.Background())
		if (err == nil) != (tc.status == 202 && tc.body == "") {
			t.Fatal("notification accepted incorrectly", err)
		}
	}
}

func TestStrictJSONRPC(t *testing.T) {
	bad := []string{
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
	}
	for _, b := range bad {
		if _, _, err := parseMessage([]byte(b), 1); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("bad RPC accepted/leaked: %q %v", b, err)
		}
	}
	for _, b := range []string{`{"jsonrpc":"2.0","method":"notifications/progress"}`, `{"jsonrpc":"2.0","method":"notifications/progress","params":{}}`} {
		if _, note, err := parseMessage([]byte(b), 1); err != nil || !note {
			t.Fatal("notification", err)
		}
	}
	if _, _, err := parseMessage([]byte(response(^uint64(0), "{}")), ^uint64(0)); err != nil {
		t.Fatal(err)
	}
}

func TestSSELimitsAndMessages(t *testing.T) {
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
		if (err == nil) != tc.ok || (tc.ok && string(raw) != "{}") {
			t.Fatal("SSE boundary", err)
		}
	}
}

func TestJSONBodyLimit(t *testing.T) {
	prefix, suffix := `{"jsonrpc":"2.0","id":1,"result":{"text":"`, `"}}`
	exact := prefix + strings.Repeat("x", maxBody-len(prefix)-len(suffix)) + suffix
	for _, extra := range []string{"", " "} {
		c := localClient(t, 3*time.Second, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, exact+extra)
		})
		_, err := c.rpc(context.Background(), "test/protocol", map[string]any{}, false)
		if (err == nil) != (extra == "") {
			t.Fatal("body limit", err)
		}
	}
}

func TestSessionAndClose(t *testing.T) {
	for _, status := range []int{200, 204, 405, 500, 302} {
		var n, del atomic.Int32
		c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "DELETE" {
				del.Add(1)
				if r.Header.Get("Mcp-Session-Id") != "opaque-session" || r.Header.Get("MCP-Protocol-Version") != protocolVersion {
					t.Error("bad delete")
				}
				w.WriteHeader(status)
				return
			}
			if n.Add(1) == 1 {
				w.Header().Set("Mcp-Session-Id", "opaque-session")
				w.Header().Set("Set-Cookie", "secret=SECRET")
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, response(1, initResult))
			} else {
				if r.Header.Get("Mcp-Session-Id") != "opaque-session" {
					t.Error("lost session")
				}
				if n.Load() == 2 {
					w.WriteHeader(202)
				} else {
					writeList(w, 2, fixturePage(fixtureTools(), ""), false)
				}
			}
		})
		if err := c.Initialize(context.Background()); err != nil {
			t.Fatal(err)
		}
		err := c.Close(context.Background())
		if (err == nil) != (status == 200 || status == 204 || status == 405) {
			t.Fatal("close", err)
		}
		if err := c.Close(context.Background()); err != nil || del.Load() != 1 || c.Initialized() {
			t.Fatal("close retry", err)
		}
	}
}

func TestSessionValidation(t *testing.T) {
	for _, values := range [][]string{{""}, {"with space"}, {"tab\t"}, {"\x7f"}, {"中文"}, {strings.Repeat("x", maxSessionID+1)}, {"a", "b"}} {
		c := NewDeepWiki(time.Second)
		if err := c.acceptSession(http.Header{"Mcp-Session-Id": values}, true); err == nil {
			t.Fatal("invalid header accepted")
		}
	}
	c := NewDeepWiki(time.Second)
	h := http.Header{"Mcp-Session-Id": {strings.Repeat("x", maxSessionID)}}
	if err := c.acceptSession(h, true); err != nil {
		t.Fatal(err)
	}
	if err := c.acceptSession(h, false); err != nil {
		t.Fatal(err)
	}
	if err := c.acceptSession(http.Header{"Mcp-Session-Id": {"changed"}}, false); err == nil {
		t.Fatal("changed session")
	}
}

func TestRedirectRefused(t *testing.T) {
	var dest atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { dest.Add(1) }))
	defer s.Close()
	for _, code := range []int{301, 302, 303, 307, 308} {
		c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, s.URL+"/SECRET", code) })
		if err := c.Initialize(context.Background()); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatal("redirect", err)
		}
	}
	if dest.Load() != 0 {
		t.Fatal("followed redirect")
	}
}

func TestTimeoutCancelAndNoRetry(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			var n atomic.Int32
			release := make(chan struct{})
			c := localClient(t, 60*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
				n.Add(1)
				decodeRequest(t, r)
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, ":waiting\n\n")
					w.(http.Flusher).Flush()
				}
				select {
				case <-r.Context().Done():
				case <-release:
				}
			})
			defer close(release)
			if err := c.Initialize(context.Background()); !errors.Is(err, context.DeadlineExceeded) || n.Load() != 1 {
				t.Fatal("timeout/retry", err)
			}
		})
	}
	entered, release := make(chan struct{}), make(chan struct{})
	c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
		decodeRequest(t, r)
		close(entered)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Initialize(ctx) }()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal("canceled", err)
	}
	var n atomic.Int32
	c2 := newClient(time.Second, roundTripFunc(func(r *http.Request) (*http.Response, error) { n.Add(1); return nil, errors.New("SECRET") }))
	if err := c2.Initialize(ctx); !errors.Is(err, context.Canceled) || n.Load() != 0 {
		t.Fatal("precancel", err)
	}
}

func TestCloseDeadlineAndCancellation(t *testing.T) {
	var n atomic.Int32
	c := newClient(time.Second, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n.Add(1)
		<-r.Context().Done()
		return nil, r.Context().Err()
	}))
	c.session = "session"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := c.Close(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatal("close deadline", err)
	}
	if err := c.Close(context.Background()); err != nil || n.Load() != 1 {
		t.Fatal("close retried", err)
	}
}

func TestCloseWaitingTimeoutSealsClient(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	c, calls := callClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		writeList(w, 3, `{"content":[{"type":"text","text":"ok"}]}`, false)
	})
	finished := make(chan error, 1)
	go func() {
		_, err := c.Call(context.Background(), "deepwiki_read_wiki_structure", `{"repoName":"a/b"}`)
		finished <- err
	}()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := c.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting Close: %v", err)
	}
	if c.Initialized() || c.Definitions() != nil {
		t.Fatal("timed-out Close did not seal snapshots")
	}
	// These must reject immediately, even while the original call holds opMu.
	if err := c.Initialize(context.Background()); err == nil {
		t.Fatal("closed Initialize accepted")
	}
	if _, err := c.Call(context.Background(), "deepwiki_read_wiki_structure", `{"repoName":"a/b"}`); err == nil {
		t.Fatal("closed Call accepted")
	}
	once.Do(func() { close(release) })
	if err := <-finished; err != nil {
		t.Fatal("in-flight call", err)
	}
	if err := c.Close(context.Background()); err != nil || calls.Load() != 1 {
		t.Fatalf("cleanup or new call: %v, calls=%d", err, calls.Load())
	}
}

func TestCloseDuringInitializeSessionAndPublication(t *testing.T) {
	for _, phase := range []string{"initialize", "tools/list"} {
		t.Run(phase, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			defer once.Do(func() { close(release) })
			var posts, deletes atomic.Int32
			c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deletes.Add(1)
					if r.Header.Get("Mcp-Session-Id") != "late-session" {
						t.Error("lost initialize session")
					}
					w.WriteHeader(http.StatusNoContent)
					return
				}
				posts.Add(1)
				obj := decodeRequest(t, r)
				var method string
				json.Unmarshal(obj["method"], &method)
				if method == phase {
					// tools/list has already passed the closed check; its complete
					// response must not publish ready after Close.
					close(entered)
					<-release
				}
				switch method {
				case "initialize":
					w.Header().Set("Mcp-Session-Id", "late-session")
					writeList(w, 1, initResult, false)
				case "notifications/initialized":
					w.WriteHeader(http.StatusAccepted)
				case "tools/list":
					writeList(w, 2, fixturePage(fixtureTools(), ""), false)
				}
			})
			finished := make(chan error, 1)
			go func() { finished <- c.Initialize(context.Background()) }()
			<-entered
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			if err := c.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			once.Do(func() { close(release) })
			if err := <-finished; err == nil {
				t.Fatal("Initialize succeeded after Close")
			}
			c.stateMu.RLock()
			published := c.ready || len(c.defs) != 0 || len(c.arrays) != 0
			c.stateMu.RUnlock()
			if published || c.Initialized() || c.Definitions() != nil {
				t.Fatal("closed initialization published a snapshot")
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
			wantPosts := int32(3)
			if phase == "initialize" {
				wantPosts = 1
			}
			if posts.Load() != wantPosts || deletes.Load() != 1 {
				t.Fatalf("unexpected requests: posts=%d deletes=%d", posts.Load(), deletes.Load())
			}
			if s, closed := c.connectionState(); s != "" || !closed {
				t.Fatal("session retained after cleanup")
			}
			if err := c.acceptSession(http.Header{"Mcp-Session-Id": {"resurrected"}}, true); err == nil {
				t.Fatal("session resurrected after cleanup")
			}
		})
	}
}

func TestCanceledCloseSealsBeforeWaiting(t *testing.T) {
	c := newClient(time.Second, roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("unexpected network request")
		return nil, errors.New("unexpected request")
	}))
	c.ready = true
	c.opMu.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := c.Close(ctx)
	c.opMu.Unlock()
	if !errors.Is(err, context.Canceled) || c.Initialized() {
		t.Fatalf("canceled Close did not seal: %v", err)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRepositoryOwnerConstraintsMatchGeneratedSchema(t *testing.T) {
	c, _ := discoveryClient(t, []string{fixturePage(fixtureTools(), "")}, false)
	if err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	repos := []string{
		"owner--name/repo", "a---b/repo", "-a/b", "a-/b",
		strings.Repeat("a", 40) + "/b", "a/b--c",
		"owner-name/repo", strings.Repeat("a-", 19) + "a/b",
		strings.Repeat("a", 39) + "/b",
	}
	for _, def := range c.Definitions() {
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(def.Function.Parameters, &schema); err != nil {
			t.Fatal(err)
		}
		var property map[string]json.RawMessage
		json.Unmarshal(schema.Properties["repoName"], &property)
		var alternatives []map[string]json.RawMessage
		if raw := property["anyOf"]; raw != nil {
			json.Unmarshal(raw, &alternatives)
		} else {
			alternatives = []map[string]json.RawMessage{property}
		}
		for _, alternative := range alternatives {
			array := alternative["items"] != nil
			if array {
				json.Unmarshal(alternative["items"], &alternative)
			}
			var pattern string
			var allOf []struct {
				Pattern string `json:"pattern"`
			}
			json.Unmarshal(alternative["pattern"], &pattern)
			json.Unmarshal(alternative["allOf"], &allOf)
			if pattern != repoPattern || len(allOf) != 1 || allOf[0].Pattern != repoOwnerPattern {
				t.Fatal("generated schema lost shared repository constraints")
			}
			bounded, owner := regexp.MustCompile(pattern), regexp.MustCompile(allOf[0].Pattern)
			for i, repo := range repos {
				want := i >= 5
				var value any = repo
				if array {
					value = []string{"valid/repo", repo}
				}
				args := map[string]any{"repoName": value}
				if def.Function.Name == "deepwiki_ask_wiki_question" {
					args["question"] = "test"
				}
				raw, _ := json.Marshal(args)
				valid := c.Validate(def.Function.Name, string(raw)) == nil
				schemaValid := bounded.MatchString(repo) && owner.MatchString(repo)
				if valid != want || schemaValid != want {
					t.Fatalf("%s array=%t repo=%q: local=%t schema=%t want=%t", def.Function.Name, array, repo, valid, schemaValid, want)
				}
			}
		}
	}
}

func TestTimeoutValidationAndTransportSanitization(t *testing.T) {
	for _, duration := range []time.Duration{0, -1, 300*time.Second + 1} {
		var n atomic.Int32
		c := newClient(duration, roundTripFunc(func(r *http.Request) (*http.Response, error) { n.Add(1); return nil, errors.New("SECRET") }))
		if err := c.Initialize(context.Background()); err == nil || n.Load() != 0 {
			t.Fatal("bad timeout sent", err)
		}
	}
	err := transportError(context.Background(), errors.New("SECRET headers"))
	if strings.Contains(err.Error(), "SECRET") {
		t.Fatal("leaked transport")
	}
}

func TestConcurrentStateReadsAndSerialOperations(t *testing.T) {
	var n atomic.Int32
	c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, response(1, initResult))
		} else {
			if n.Load() == 2 {
				w.WriteHeader(202)
			} else {
				writeList(w, 2, fixturePage(fixtureTools(), ""), false)
			}
		}
	})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.Initialize(context.Background()); err != nil {
				t.Error(err)
			}
			c.Initialized()
			c.connectionState()
			c.Definitions()
			c.Validate("deepwiki_read_wiki_structure", `{"repoName":"a/b"}`)
		}()
	}
	wg.Wait()
	if n.Load() != 3 {
		t.Fatal("duplicate handshake")
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Every discovery test uses the full handshake and only a local HTTP transport.
func discoveryClient(t *testing.T, pages []string, sse bool) (*Client, *atomic.Int32) {
	t.Helper()
	n := new(atomic.Int32)
	c := localClient(t, 3*time.Second, func(w http.ResponseWriter, r *http.Request) {
		obj := decodeRequest(t, r)
		count := int(n.Add(1))
		switch count {
		case 1:
			writeList(w, 1, initResult, false)
		case 2:
			w.WriteHeader(202)
		default:
			page := count - 3
			if page >= len(pages) {
				t.Error("unexpected retry/page")
				w.WriteHeader(500)
				return
			}
			if string(obj["method"]) != `"tools/list"` || string(obj["id"]) != fmt.Sprint(count-1) {
				t.Error("bad list method/id")
			}
			params, err := object(obj["params"])
			if err != nil {
				t.Error(err)
			}
			if page == 0 {
				if len(params) != 0 {
					t.Error("initial cursor sent")
				}
			} else {
				prev, _ := object([]byte(pages[page-1]))
				if len(params) != 1 || !bytes.Equal(params["cursor"], prev["nextCursor"]) {
					t.Error("cursor not propagated")
				}
			}
			writeList(w, uint64(count-1), pages[page], sse)
		}
	})
	return c, n
}

func TestDiscoveryPaginationAndLimits(t *testing.T) {
	for _, count := range []int{1, 8, 9} {
		t.Run(fmt.Sprintf("pages%d", count), func(t *testing.T) {
			var pages []string
			for i := 0; i < count; i++ {
				tools := []map[string]any{}
				if i == 0 {
					tools = fixtureTools()
				}
				cursor := ""
				if i+1 < count {
					cursor = fmt.Sprintf("page-%d", i+1)
				}
				pages = append(pages, fixturePage(tools, cursor))
			}
			c, n := discoveryClient(t, pages, true)
			err := c.Initialize(context.Background())
			if (err == nil) != (count <= 8) || c.Initialized() != (count <= 8) {
				t.Fatal("page boundary", err)
			}
			want := count
			if want > 8 {
				want = 8
			}
			if int(n.Load()) != want+2 {
				t.Fatal("page count", n.Load())
			}
		})
	}
	for _, count := range []int{64, 65} {
		tools := fixtureTools()
		for i := len(tools); i < count; i++ {
			// Unknown descriptors need no compatible schema and are not exposed.
			tools = append(tools, map[string]any{"name": fmt.Sprintf("unknown_%d", i), "inputSchema": false})
		}
		c, _ := discoveryClient(t, []string{fixturePage(tools[:32], "next"), fixturePage(tools[32:], "")}, false)
		err := c.Initialize(context.Background())
		if (err == nil) != (count == 64) {
			t.Fatal("tool count boundary", count, err)
		}
		if count == 64 && len(c.Definitions()) != 3 {
			t.Fatal("unknown tools exposed")
		}
	}
}

func TestDiscoveryFailuresAreAtomicAndNotRetried(t *testing.T) {
	full := fixtureTools()
	cases := map[string][]string{
		"missing":           {fixturePage(full[:2], "")},
		"duplicate":         {fixturePage(full, "next"), fixturePage(full[:1], "")},
		"unknown-duplicate": {fixturePage(append(fixtureTools(), map[string]any{"name": "unknown"}), "next"), fixturePage([]map[string]any{{"name": "unknown"}}, "")},
		"loop":              {fixturePage(full, "same"), fixturePage([]map[string]any{}, "same")},
		"missing-tools":     {`{}`},
		"null-tools":        {`{"tools":null}`},
		"object-tools":      {`{"tools":{}}`},
		"null-descriptor":   {`{"tools":[null]}`},
		"null-cursor":       {fixturePage(full, "next"), `{"tools":[],"nextCursor":null}`},
		"empty-cursor":      {fixturePage(full, "next"), `{"tools":[],"nextCursor":""}`},
		"wrong-cursor":      {fixturePage(full, "next"), `{"tools":[],"nextCursor":1}`},
		"long-cursor":       {fixturePage(full, strings.Repeat("x", maxArguments+1))},
	}
	for _, name := range []any{"", "illegal name", "bad/name", "中文", strings.Repeat("x", 129), nil, 42} {
		cases[fmt.Sprintf("name-%v", name)] = []string{fixturePage(append(fixtureTools(), map[string]any{"name": name}), "")}
	}
	bad := fixtureTools()
	bad[2]["inputSchema"] = json.RawMessage(strings.Replace(askSchema, `"string"`, `"integer"`, 1))
	cases["late-schema"] = []string{fixturePage(bad[:2], "next"), fixturePage(bad[2:], "")}
	for _, description := range []any{nil, 42, true} {
		tools := fixtureTools()
		tools[0]["description"] = description
		cases[fmt.Sprintf("description-%v", description)] = []string{fixturePage(tools, "")}
	}
	for name, pages := range cases {
		t.Run(name, func(t *testing.T) {
			c, n := discoveryClient(t, pages, false)
			if err := c.Initialize(context.Background()); err == nil {
				t.Fatal("invalid discovery accepted")
			}
			if c.Initialized() || c.Definitions() != nil || c.Validate("deepwiki_read_wiki_structure", `{"repoName":"a/b"}`) == nil {
				t.Fatal("partial snapshot published")
			}
			before := n.Load()
			if err := c.Initialize(context.Background()); err == nil || n.Load() != before {
				t.Fatal("discovery retried")
			}
		})
	}
}

func TestDiscoveryPublishesOnlyAfterFinalPage(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var n atomic.Int32
	c := localClient(t, 3*time.Second, func(w http.ResponseWriter, r *http.Request) {
		decodeRequest(t, r)
		switch n.Add(1) {
		case 1:
			writeList(w, 1, initResult, false)
		case 2:
			w.WriteHeader(202)
		case 3:
			writeList(w, 2, fixturePage(fixtureTools(), "last"), false)
		case 4:
			close(entered)
			<-release
			writeList(w, 3, fixturePage([]map[string]any{}, ""), false)
		}
	})
	done := make(chan error, 1)
	go func() { done <- c.Initialize(context.Background()) }()
	<-entered
	premature := c.Initialized() || len(c.Definitions()) != 0 || c.Validate("deepwiki_read_wiki_structure", `{"repoName":"a/b"}`) == nil
	close(release)
	if err := <-done; err != nil || premature || !c.Initialized() {
		t.Fatal("non-atomic publication", err)
	}
}

func TestFiniteSchemas(t *testing.T) {
	cases := []struct {
		name, schema string
		array, ok    bool
	}{
		{"read_wiki_structure", readSchema, false, true},
		{"read_wiki_contents", readSchema, false, true},
		{"ask_wiki_question", askSchema, true, true},
		{"ask_wiki_question", strings.Replace(askSchema, `{"anyOf":[{"type":"string"},{"type":"array","items":{"type":"string"}}],"description":"Up to ten repositories"}`, `{"type":"string"}`, 1), false, true},
		{"ask_wiki_question", strings.Replace(askSchema, `[{"type":"string"},{"type":"array","items":{"type":"string"}}]`, `[{"type":"array","items":{"type":"string"}},{"type":"string"}]`, 1), true, true},
	}
	for _, schema := range []string{
		`null`, `{}`, strings.Replace(readSchema, `"object"`, `"array"`, 1),
		strings.Replace(readSchema, `"additionalProperties":false`, `"additionalProperties":true`, 1),
		strings.Replace(readSchema, `,"additionalProperties":false`, ``, 1),
		strings.Replace(readSchema, `"required":["repoName"]`, `"required":[]`, 1),
		strings.Replace(readSchema, `"required":["repoName"]`, `"required":["other"]`, 1),
		strings.Replace(readSchema, `"type":"string"`, `"type":["string","null"]`, 1),
		strings.Replace(readSchema, `"type":"string"`, `"type":"string","minLength":1`, 1),
		strings.Replace(readSchema, `"type":"string"`, `"type":"string","enum":["a/b"]`, 1),
		strings.Replace(readSchema, `"type":"string"`, `"$ref":"#/definitions/repo"`, 1),
		strings.Replace(readSchema, `"type":"object"`, `"type":"object","allOf":[]`, 1),
		strings.Replace(readSchema, `"type":"object"`, `"type":"object","unevaluatedProperties":false`, 1),
		strings.Replace(readSchema, `"type":"object"`, `"type":"object","patternProperties":{}`, 1),
		strings.Replace(readSchema, `"type":"object"`, `"type":"object","unknown":true`, 1),
		strings.Replace(readSchema, `"description":"Public repository"`, `"description":null`, 1),
	} {
		cases = append(cases, struct {
			name, schema string
			array, ok    bool
		}{"read_wiki_structure", schema, false, false})
	}
	for _, schema := range []string{
		strings.Replace(askSchema, `"anyOf"`, `"oneOf"`, 1),
		strings.Replace(askSchema, `"items":{"type":"string"}`, `"items":{"type":"integer"}`, 1),
		strings.Replace(askSchema, `"items":{"type":"string"}`, `"items":{"type":"string"},"maxItems":10`, 1),
		strings.Replace(askSchema, `{"type":"array","items":{"type":"string"}}`, `{"type":"string"}`, 1),
		strings.Replace(askSchema, `"required":["repoName","question"]`, `"required":["repoName","repoName"]`, 1),
		strings.Replace(askSchema, `"question":{"type":"string"`, `"question":{"type":"number"`, 1),
		strings.Replace(askSchema, `"question":{"type":"string"`, `"question":{"type":"string","maxLength":16384`, 1),
		strings.Replace(askSchema, `"properties":{`, `"properties":{"extra":{"type":"string"},`, 1),
	} {
		cases = append(cases, struct {
			name, schema string
			array, ok    bool
		}{"ask_wiki_question", schema, false, false})
	}
	for i, tc := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			tools := fixtureTools()
			for _, tool := range tools {
				if tool["name"] == tc.name {
					tool["inputSchema"] = json.RawMessage(tc.schema)
				}
			}
			c, _ := discoveryClient(t, []string{fixturePage(tools, "")}, false)
			err := c.Initialize(context.Background())
			if (err == nil) != tc.ok {
				t.Fatal("schema acceptance", tc.schema, err)
			}
			if tc.ok && c.arrays["deepwiki_"+tc.name] != tc.array {
				t.Fatal("union contract lost")
			}
		})
	}
}

func TestDefinitionsMetadataAndDeepCopy(t *testing.T) {
	tools := fixtureTools()
	for _, tool := range tools {
		raw := string(tool["inputSchema"].(json.RawMessage))
		tool["inputSchema"] = json.RawMessage(strings.Replace(raw, `"type":"object"`, `"type":"object","title":"REMOTE_INSTRUCTION","$comment":"ignored","default":null,"examples":[],"deprecated":false,"readOnly":true,"writeOnly":false`, 1))
	}
	c, n := discoveryClient(t, []string{fixturePage(tools, "")}, false)
	if err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	defs := c.Definitions()
	if len(defs) != 3 || defs[0].Function.Name != "deepwiki_ask_wiki_question" || defs[1].Function.Name != "deepwiki_read_wiki_contents" || defs[2].Function.Name != "deepwiki_read_wiki_structure" {
		t.Fatal("unstable names/order")
	}
	b, _ := json.Marshal(defs)
	for _, untrusted := range []string{"SECRET", "REMOTE_INSTRUCTION", "readOnlyHint", "Untrusted title"} {
		if bytes.Contains(b, []byte(untrusted)) {
			t.Fatal("remote instructions copied")
		}
	}
	schema, _ := object(defs[0].Function.Parameters)
	props, _ := object(schema["properties"])
	question, _ := object(props["question"])
	if question["maxLength"] != nil || !bytes.Contains(question["description"], []byte("16384 UTF-8 bytes")) || !strings.Contains(defs[0].Function.Description, "32768 bytes") {
		t.Fatal("byte limits misrepresented")
	}
	defs[0].Function.Name = "changed"
	defs[0].Function.Description = "changed"
	defs[0].Function.Parameters[0] = '!'
	again, _ := json.Marshal(c.Definitions())
	if !bytes.Equal(b, again) || n.Load() != 3 {
		t.Fatal("snapshot aliased or definitions contacted network")
	}
}

func TestDefinitionsBudget(t *testing.T) {
	tools := fixtureTools()
	c, _ := discoveryClient(t, []string{fixturePage(tools, "")}, false)
	if err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(c.Definitions())
	size := len(encoded)
	for _, tool := range tools {
		description, _ := json.Marshal(tool["description"])
		schema, _ := json.Marshal(tool["inputSchema"])
		size += len(description) + len(schema)
	}
	for _, extra := range []int{0, 1} {
		t.Run(fmt.Sprint(extra), func(t *testing.T) {
			tools := fixtureTools()
			tools[0]["description"] = "REMOTE_INSTRUCTION" + strings.Repeat("x", maxDefinitions-size+extra)
			client, _ := discoveryClient(t, []string{fixturePage(tools, "")}, false)
			err := client.Initialize(context.Background())
			if (err == nil) != (extra == 0) {
				t.Fatal("64 KiB combined boundary", err)
			}
		})
	}
	// Schema annotations also count, even though they are not forwarded.
	tools = fixtureTools()
	tools[0]["inputSchema"] = json.RawMessage(strings.Replace(readSchema, `"type":"object"`, `"type":"object","description":"`+strings.Repeat("x", maxDefinitions)+`"`, 1))
	c, _ = discoveryClient(t, []string{fixturePage(tools, "")}, false)
	if err := c.Initialize(context.Background()); err == nil || c.Definitions() != nil {
		t.Fatal("oversized accepted schema")
	}
}

func TestValidateStrictArgumentsAndLimits(t *testing.T) {
	c, n := discoveryClient(t, []string{fixturePage(fixtureTools(), "")}, false)
	if c.Definitions() != nil || c.Validate("deepwiki_read_wiki_structure", `{"repoName":"a/b"}`) == nil {
		t.Fatal("uninitialized accepted")
	}
	if err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	read, ask := "deepwiki_read_wiki_structure", "deepwiki_ask_wiki_question"
	args := func(repo any, question string) string {
		b, _ := json.Marshal(map[string]any{"repoName": repo, "question": question})
		return string(b)
	}
	for _, repo := range []string{"a/b", "A-Z/.repo", "a/..repo", "a/...", "a/-", "a/_", strings.Repeat("a", 39) + "/" + strings.Repeat("b", 100)} {
		b, _ := json.Marshal(map[string]string{"repoName": repo})
		if err := c.Validate(read, string(b)); err != nil || !githubRepo.MatchString(repo) {
			t.Fatal("valid GitHub repo", repo, err)
		}
	}
	for _, repo := range []string{"", "/a/b", "a/b/c", "https://github.com/a/b", "../repo", "a/.", "a/..", "-a/b", "a-/b", "a b/c", "中文/b", "a/中文", "a/b\\c", "a/b%2f", "a/b?x", "a/\n", strings.Repeat("a", 40) + "/b", "a/" + strings.Repeat("b", 101), "a/" + strings.Repeat("b", 257)} {
		b, _ := json.Marshal(map[string]string{"repoName": repo})
		if err := c.Validate(read, string(b)); err == nil {
			t.Fatal("invalid repo accepted", repo)
		}
		if (repo == "a/." || repo == "a/..") && githubRepo.MatchString(repo) {
			t.Fatal("schema disagrees with repo validation")
		}
	}
	for _, bad := range []string{
		`null`, `[]`, `{}`, `{"repoName":null}`, `{"repoName":42}`, `{"repoName":["a/b"]}`,
		`{"repoName":"a/b","question":"x"}`, `{"repoName":"a/b","extra":null}`,
		`{"repoName":"a/b","repoName":"c/d"}`, `{"repoName":"a/b","\u0072epoName":"c/d"}`,
		`{"repoName":"a/b"} {}`, `{"repoName":"a/b"} trailing`,
		"{\"repoName\":\"a/\xff\"}",
	} {
		if err := c.Validate(read, bad); err == nil {
			t.Fatal("invalid JSON args accepted", bad)
		}
	}
	for _, bad := range []string{
		`{"repoName":"a/b"}`, `{"repoName":"a/b","question":null}`, `{"repoName":"a/b","question":42}`,
		`{"repoName":[],"question":"x"}`, `{"repoName":[null],"question":"x"}`,
		`{"repoName":["a/b",42],"question":"x"}`, `{"repoName":["a/b","../r"],"question":"x"}`,
		`{"repoName":"a/b","question":"x","question":"y"}`, `{"repoName":"a/b","question":"x","extra":false}`,
	} {
		if err := c.Validate(ask, bad); err == nil {
			t.Fatal("invalid ask args accepted", bad)
		}
	}
	for _, count := range []int{0, 1, 10, 11} {
		repos := make([]string, count)
		for i := range repos {
			repos[i] = "a/b"
		}
		err := c.Validate(ask, args(repos, "中文 question\nnext"))
		if (err == nil) != (count >= 1 && count <= 10) {
			t.Fatal("array boundary", count, err)
		}
	}
	for _, q := range []string{"", " \n ", "\u2003", "x\x00", "x\t", "x\r", "x\x1b", "x\x7f", "x\u0085", strings.Repeat("a", maxQuestion+1), strings.Repeat("中", maxQuestion/3+1)} {
		if err := c.Validate(ask, args("a/b", q)); err == nil {
			t.Fatal("invalid question", len(q))
		}
	}
	for _, q := range []string{"x\n中文", strings.Repeat("a", maxQuestion), strings.Repeat("中", maxQuestion/3) + "a"} {
		if err := c.Validate(ask, args("a/b", q)); err != nil {
			t.Fatal("valid question byte boundary", len(q), err)
		}
	}
	if err := c.Validate(ask, `{"repoName":"a/b","question":"\u4e2d\u6587\n\"quoted\""}`); err != nil {
		t.Fatal("escaped Unicode", err)
	}
	base := `{"repoName":"a/b"}`
	for _, extra := range []int{0, 1} {
		padded := base + strings.Repeat(" ", maxArguments-len(base)+extra)
		if err := c.Validate(read, padded); (err == nil) != (extra == 0) {
			t.Fatal("32 KiB raw boundary", err)
		}
	}
	escaped := `{"repoName":"a/b","question":"` + strings.Repeat(`\u0061`, 5500) + `"}`
	if c.Validate(ask, escaped) == nil {
		t.Fatal("raw escaped bytes not bounded")
	}
	for _, name := range []string{"read_wiki_structure", "deepwiki_unknown", "deepwiki_ask_question", "deepwiki_"} {
		if c.Validate(name, base) == nil {
			t.Fatal("unknown identity accepted")
		}
	}
	if n.Load() != 3 {
		t.Fatal("Validate contacted network")
	}
	if err := c.Close(context.Background()); err != nil || c.Definitions() != nil || c.Validate(read, base) == nil || n.Load() != 3 {
		t.Fatal("closed state", err)
	}
}

func TestValidatePreservesStringOnlyAskContract(t *testing.T) {
	tools := fixtureTools()
	tools[2]["inputSchema"] = json.RawMessage(`{"type":"object","properties":{"repoName":{"type":"string"},"question":{"type":"string"}},"required":["question","repoName"],"additionalProperties":false}`)
	c, n := discoveryClient(t, []string{fixturePage(tools, "")}, false)
	if err := c.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Validate("deepwiki_ask_wiki_question", `{"repoName":"a/b","question":"x"}`); err != nil {
		t.Fatal(err)
	}
	if c.Validate("deepwiki_ask_wiki_question", `{"repoName":["a/b"],"question":"x"}`) == nil || bytes.Contains(c.Definitions()[0].Function.Parameters, []byte("anyOf")) || n.Load() != 3 {
		t.Fatal("string-only contract relaxed")
	}
}

func TestDiscoveryProtocolFailuresAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"wrong-id", 200, response(3, fixturePage(fixtureTools(), ""))},
		{"rpc-error", 200, `{"jsonrpc":"2.0","id":2,"error":{"code":-1,"message":"SECRET"}}`},
		{"duplicate-json", 200, response(2, `{"tools":[],"tools":[]}`)},
		{"invalid-utf8", 200, response(2, "{\"tools\":[],\"text\":\"\xff\"}")},
		{"trailing-json", 200, response(2, fixturePage(fixtureTools(), "")) + "{}"},
		{"empty-rpc", 202, ""},
		{"http-error", 500, "SECRET"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var n atomic.Int32
			c := localClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
				decodeRequest(t, r)
				switch n.Add(1) {
				case 1:
					writeList(w, 1, initResult, false)
				case 2:
					w.WriteHeader(202)
				default:
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
				}
			})
			if err := c.Initialize(context.Background()); err == nil || strings.Contains(err.Error(), "SECRET") || c.Definitions() != nil {
				t.Fatal("invalid list response accepted/leaked", err)
			}
			if err := c.Initialize(context.Background()); err == nil || n.Load() != 3 {
				t.Fatal("list retried")
			}
		})
	}
	for _, cancelEarly := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel-%t", cancelEarly), func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var n atomic.Int32
			c := localClient(t, 100*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
				decodeRequest(t, r)
				switch n.Add(1) {
				case 1:
					writeList(w, 1, initResult, false)
				case 2:
					w.WriteHeader(202)
				default:
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, ":waiting\n\n")
					w.(http.Flusher).Flush()
					close(entered)
					select {
					case <-r.Context().Done():
					case <-release:
					}
				}
			})
			defer close(release)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- c.Initialize(ctx) }()
			<-entered
			want := context.DeadlineExceeded
			if cancelEarly {
				cancel()
				want = context.Canceled
			}
			if err := <-done; !errors.Is(err, want) || c.Initialized() || c.Definitions() != nil {
				t.Fatal("list timeout/cancellation", err)
			}
			if err := c.Initialize(context.Background()); err == nil || n.Load() != 3 {
				t.Fatal("cancelled discovery retried")
			}
		})
	}
}

// Call fixtures run the full handshake, never the production network.
func callClient(t *testing.T, timeout time.Duration, handler http.HandlerFunc) (*Client, *atomic.Int32) {
	t.Helper()
	n := new(atomic.Int32)
	c := localClient(t, timeout, func(w http.ResponseWriter, r *http.Request) {
		obj := decodeRequest(t, r)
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

func TestCallJSONSSEAndMapping(t *testing.T) {
	for _, sse := range []bool{false, true} {
		t.Run(fmt.Sprint(sse), func(t *testing.T) {
			var received atomic.Int32
			names := []string{"read_wiki_structure", "read_wiki_contents", "ask_wiki_question"}
			args := []string{`{"repoName":"a/b"}`, `{"repoName":"a/b"}`, `{"repoName":["a/b","c/d"],"question":"中文\nwhy?"}`}
			c, n := callClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
				// callClient decoded the body; restore/read through GetBody is not
				// available on server requests. Capture it in a transport below.
				i := received.Add(1) - 1
				writeList(w, uint64(i+3), `{"content":[{"type":"text","text":"one\n"},{"type":"text","text":"中文"}],"structuredContent":{"result":"one\n中文"},"isError":false}`, sse)
			})
			base := c.http.Transport
			c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body, err := r.GetBody()
				if err != nil {
					t.Error(err)
					return nil, err
				}
				obj := decodeRequest(t, &http.Request{Body: body})
				body.Close()
				i := int(received.Load())
				params, _ := object(obj["params"])
				if string(params["name"]) != `"`+names[i]+`"` || string(params["arguments"]) != args[i] || len(params) != 2 ||
					string(obj["method"]) != `"tools/call"` || r.Header.Get("MCP-Protocol-Version") != protocolVersion {
					t.Error("incorrect original name/arguments/headers")
				}
				return base.RoundTrip(r)
			})
			for i, name := range names {
				result, err := c.Call(context.Background(), "deepwiki_"+name, args[i])
				if err != nil || result.Source != "DeepWiki" || result.Text != "one\n中文" || result.IsError || result.Truncated || result.Error != "" {
					t.Fatal("call result", result, err)
				}
				b, err := json.Marshal(result)
				if err != nil || bytes.Count(b, []byte("one")) != 1 {
					t.Fatal("structured duplicated", string(b), err)
				}
			}
			if n.Load() != 3 {
				t.Fatal("retry")
			}
		})
	}
}

func TestCallResultFixtures(t *testing.T) {
	textJSON := func(text string) string {
		b, _ := json.Marshal(text)
		return `{"content":[{"type":"text","text":` + string(b) + `}]}`
	}
	cases := []struct {
		name, raw, text, code string
		truncated             bool
	}{
		{"empty", `{"content":[]}`, "", "", false},
		{"structured", `{"content":[],"structuredContent":{"result":"fallback中文"}}`, "fallback中文", "", false},
		{"empty-text-fallback", `{"content":[{"type":"text","text":""}],"structuredContent":{"result":"fallback"}}`, "fallback", "", false},
		{"text-wins", `{"content":[{"type":"text","text":"text"}],"structuredContent":{"result":"different"}}`, "text", "", false},
		{"remote-error", `{"content":[{"type":"text","text":"SECRET remote details"}],"isError":true}`, "SECRET remote details", "remote_tool_error", false},
		{"empty-error", `{"content":[],"isError":true}`, "", "remote_tool_error", false},
		{"metadata", `{"content":[{"type":"text","text":"ok","annotations":{"audience":["user"]},"_meta":{}}],"_meta":{"ignored":"SECRET"}}`, "ok", "", false},
		{"surrogate-pair", `{"content":[{"type":"text","text":"\ud83d\ude00"}]}`, "😀", "", false},
		{"literal-replacement", textJSON("�"), "�", "", false},
		{"exact", textJSON(strings.Repeat("a", MaxResultTextBytes)), strings.Repeat("a", MaxResultTextBytes), "", false},
		{"truncate", textJSON(strings.Repeat("a", MaxResultTextBytes+1)), strings.Repeat("a", MaxResultTextBytes), "", true},
		{"error-truncate", `{"content":[],"structuredContent":{"result":"` + strings.Repeat("a", MaxResultTextBytes+1) + `"},"isError":true}`, strings.Repeat("a", MaxResultTextBytes), "remote_tool_error", true},
		{"utf8-prefix", `{"content":[{"type":"text","text":"` + strings.Repeat("a", MaxResultTextBytes-1) + `中"},{"type":"text","text":"z"}]}`, strings.Repeat("a", MaxResultTextBytes-1), "", true},
		{"structured-truncate", `{"content":[],"structuredContent":{"result":"` + strings.Repeat("中", MaxResultTextBytes/3+1) + `"}}`, strings.Repeat("中", MaxResultTextBytes/3), "", true},
		{"control-escaping", textJSON(strings.Repeat("\x01", MaxResultTextBytes)), strings.Repeat("\x01", MaxResultTextBytes), "", false},
		{"terminal-controls", textJSON("\x1b[31m\t\r\n\u0085"), "\x1b[31m\t\r\n\u0085", "", false},
	}
	for _, typ := range []string{"image", "audio", "resource", "resource_link", "unknown"} {
		cases = append(cases, struct {
			name, raw, text, code string
			truncated             bool
		}{typ, `{"content":[{"type":"text","text":"partial"},{"type":"` + typ + `","uri":"https://example.invalid/SECRET","data":"SECRET"}]}`, "", "unsupported_content", false})
	}
	for i, raw := range []string{
		`null`, `[]`, `{}`, `{"content":null}`, `{"content":{}}`, `{"content":[null]}`,
		`{"content":[{}]}`, `{"content":[{"type":null}]}`, `{"content":[{"type":42}]}`,
		`{"content":[{"type":"text"}]}`, `{"content":[{"type":"text","text":null}]}`,
		`{"content":[{"type":"text","text":42}]}`, `{"content":[],"isError":null}`,
		`{"content":[],"isError":"true"}`, `{"content":[],"structuredContent":null}`,
		`{"content":[],"structuredContent":[]}`, `{"content":[],"structuredContent":{}}`,
		`{"content":[],"structuredContent":{"result":null}}`, `{"content":[],"structuredContent":{"result":1}}`,
		`{"content":[],"structuredContent":{"result":"x","extra":true}}`,
		`{"content":[{"type":"text","text":"x","extra":true}]}`, `{"content":[],"extra":true}`,
		`{"content":[],"_meta":null}`, `{"content":[{"type":"text","text":"x","annotations":null}]}`,
		`{"content":[],"content":[]}`, `{"content":[{"type":"text","text":"x","\u0074ext":"y"}]}`,
		`{"content":[{"type":"text","text":"\u0000"}]}`, `{"content":[],"structuredContent":{"result":"\u0000"}}`,
		`{"content":[{"type":"text","text":"\ud800"}]}`, `{"content":[{"type":"text","text":"\udc00"}]}`,
		`{"content":[{"type":"text","text":"\ud800\u0041"}]}`,
		"{\"content\":[{\"type\":\"text\",\"text\":\"\xff\"}]}",
		textJSON(strings.Repeat("a", MaxResultTextBytes))[:len(textJSON(strings.Repeat("a", MaxResultTextBytes)))-2] + `,{"type":"text","text":"\u0000"}]}`,
	} {
		cases = append(cases, struct {
			name, raw, text, code string
			truncated             bool
		}{fmt.Sprintf("invalid-%d", i), raw, "", "invalid_result", false})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, n := callClient(t, 3*time.Second, func(w http.ResponseWriter, r *http.Request) {
				writeList(w, 3, tc.raw, false)
			})
			result, err := c.Call(context.Background(), "deepwiki_read_wiki_structure", `{"repoName":"a/b"}`)
			// Invalid JSON is rejected by rpc before the result converter.
			code := tc.code
			if strictJSON([]byte(tc.raw)) != nil || tc.raw == "null" || tc.raw == "[]" {
				code = "call_failed"
			}
			if (err != nil) != (code != "") || result.Text != tc.text || result.Error != code ||
				result.IsError != (code != "") || result.Truncated != tc.truncated || n.Load() != 1 {
				t.Fatalf("result text=%d code=%s flags=%v/%v err=%v", len(result.Text), result.Error, result.IsError, result.Truncated, err)
			}
			if err != nil && strings.Contains(err.Error(), "SECRET") {
				t.Fatal("remote error leaked")
			}
			b, marshalErr := json.Marshal(result)
			if marshalErr != nil || len(b) > MaxResultJSONBytes || !utf8.Valid(b) ||
				bytes.Contains(b, []byte{0}) || bytes.Contains(b, []byte{0x1b}) {
				t.Fatal("unsafe/unbounded JSON", marshalErr, len(b))
			}
			var decoded Result
			if json.Unmarshal(b, &decoded) != nil || decoded.Text != tc.text {
				t.Fatal("JSON round trip")
			}
		})
	}
}

func TestCallInvalidBeforeHTTP(t *testing.T) {
	var sent atomic.Int32
	c := newClient(time.Second, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sent.Add(1)
		return nil, errors.New("SECRET")
	}))
	if _, err := c.Call(context.Background(), "deepwiki_read_wiki_structure", `{"repoName":"a/b"}`); err == nil || sent.Load() != 0 {
		t.Fatal("uninitialized sent")
	}
	ready, n := discoveryClient(t, []string{fixturePage(fixtureTools(), "")}, false)
	if err := ready.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, args string }{
		{"read_wiki_structure", `{"repoName":"a/b"}`},
		{"deepwiki_unknown", `{"repoName":"a/b"}`},
		{"deepwiki_ask_question", `{"repoName":"a/b"}`},
		{"deepwiki_read_wiki_structure", `{"repoName":"../x"}`},
		{"deepwiki_read_wiki_structure", `{"repoName":null}`},
		{"deepwiki_read_wiki_structure", `{"repoName":"a/b","repoName":"c/d"}`},
		{"deepwiki_read_wiki_structure", `{"repoName":"a/b","extra":1}`},
		{"deepwiki_read_wiki_structure", `{"repoName":"a/b"}{}`},
		{"deepwiki_ask_wiki_question", `{"repoName":"a/b","question":"\ud800"}`},
		{"deepwiki_ask_wiki_question", `{"repoName":"a/b","question":"\u0000"}`},
		{"deepwiki_read_wiki_structure", strings.Repeat(" ", maxArguments+1)},
	} {
		if _, err := ready.Call(context.Background(), tc.name, tc.args); err == nil || n.Load() != 3 {
			t.Fatal("invalid call sent", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ready.Call(ctx, "deepwiki_read_wiki_structure", `{"repoName":"a/b"}`); !errors.Is(err, context.Canceled) || n.Load() != 3 {
		t.Fatal("precanceled sent", err)
	}
	if err := ready.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := ready.Call(context.Background(), "deepwiki_read_wiki_structure", `{"repoName":"a/b"}`); err == nil || n.Load() != 3 {
		t.Fatal("closed sent")
	}
}

func TestCallFailuresAndNoRetry(t *testing.T) {
	for _, tc := range []struct {
		name, body, media string
		status            int
	}{
		{"http", "SECRET", "application/json", 500},
		{"session-expired", "SECRET", "application/json", 404},
		{"rpc", `{"jsonrpc":"2.0","id":3,"error":{"code":-1,"message":"SECRET","data":"SECRET"}}`, "application/json", 200},
		{"wrong-id", response(4, `{"content":[]}`), "application/json", 200},
		{"empty", "", "application/json", 202},
		{"body-limit", strings.Repeat("x", maxBody+1), "application/json", 200},
		{"event-limit", "data: " + response(3, `{"content":[{"type":"text","text":"`+strings.Repeat("x", maxEvent)+`"}]}`) + "\n\n", "text/event-stream", 200},
		{"total-sse-limit", strings.Repeat(":"+strings.Repeat("x", maxEvent-3)+"\n\n", 4) + "data: " + response(3, `{"content":[]}`) + "\n\n", "text/event-stream", 200},
		{"incomplete-sse", "data: " + response(3, `{"content":[]}`) + "\n", "text/event-stream", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, n := callClient(t, 3*time.Second, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.media)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			result, err := c.Call(context.Background(), "deepwiki_read_wiki_structure", `{"repoName":"a/b"}`)
			if err == nil || strings.Contains(err.Error(), "SECRET") || !result.IsError || result.Text != "" || result.Error != "call_failed" || n.Load() != 1 {
				t.Fatal("failure/retry/leak", result, err)
			}
		})
	}
	c, _ := callClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {})
	var n atomic.Int32
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n.Add(1)
		return nil, errors.New("SECRET url headers")
	})
	if _, err := c.Call(context.Background(), "deepwiki_read_wiki_structure", `{"repoName":"a/b"}`); err == nil || strings.Contains(err.Error(), "SECRET") || n.Load() != 1 {
		t.Fatal("transport leak/retry", err)
	}
}

func TestCallTimeoutCancellationAndLock(t *testing.T) {
	for _, media := range []string{"", "application/json", "text/event-stream"} {
		for _, cancelEarly := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s-cancel-%t", media, cancelEarly), func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{})
				c, n := callClient(t, 150*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
					if media != "" {
						w.Header().Set("Content-Type", media)
						w.WriteHeader(200)
						if media == "text/event-stream" {
							fmt.Fprint(w, ":waiting\n\n")
						} else {
							fmt.Fprint(w, `{"jsonrpc":`)
						}
						w.(http.Flusher).Flush()
					}
					close(entered)
					select {
					case <-r.Context().Done():
					case <-release:
					}
				})
				defer close(release)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					result, err := c.Call(ctx, "deepwiki_read_wiki_structure", `{"repoName":"a/b"}`)
					if !result.IsError || result.Error != "call_failed" {
						t.Error("timeout result not failure")
					}
					done <- err
				}()
				<-entered
				// Waiting for the serial lock is context-cancelable and sends no
				// second request. Invalid arguments do not even wait for it.
				wait, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
				defer stop()
				if _, err := c.Call(wait, "deepwiki_read_wiki_structure", `{"repoName":"a/b"}`); !errors.Is(err, context.DeadlineExceeded) || n.Load() != 1 {
					t.Fatal("lock wait sent", err)
				}
				if _, err := c.Call(context.Background(), "deepwiki_read_wiki_structure", `{}`); err == nil {
					t.Fatal("invalid waited")
				}
				want := context.DeadlineExceeded
				if cancelEarly {
					cancel()
					want = context.Canceled
				}
				if err := <-done; !errors.Is(err, want) || strings.Contains(err.Error(), "SECRET") || n.Load() != 1 {
					t.Fatal("timeout/cancel/retry", err)
				}
			})
		}
	}
}

func TestCallConcurrentSnapshotsCallsAndClose(t *testing.T) {
	var active, maxActive, ids atomic.Int32
	c, n := callClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
		if active.Add(1) != 1 {
			maxActive.Store(1)
		}
		defer active.Add(-1)
		// Request IDs start at 3, calls are serialized.
		writeList(w, uint64(ids.Add(1)+2), `{"content":[{"type":"text","text":"ok"}]}`, false)
	})
	// Ensure this test actually exercises parallel calls before racing Close.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Definitions()
			c.Initialized()
			c.Validate("deepwiki_read_wiki_structure", `{"repoName":"a/b"}`)
			result, err := c.Call(context.Background(), "deepwiki_read_wiki_structure", `{"repoName":"a/b"}`)
			if err != nil || result.Text != "ok" {
				t.Error("bad concurrent result", err)
			}
		}()
	}
	wg.Wait()
	if n.Load() != 12 {
		t.Fatal("concurrent calls did not execute")
	}
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Definitions()
			c.Initialized()
			c.Validate("deepwiki_read_wiki_structure", `{"repoName":"a/b"}`)
			c.Call(context.Background(), "deepwiki_read_wiki_structure", `{"repoName":"a/b"}`)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := c.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	wg.Wait()
	if maxActive.Load() != 0 || c.Initialized() {
		t.Fatal("nonserialized or close lost")
	}
	before := n.Load()
	if _, err := c.Call(context.Background(), "deepwiki_read_wiki_structure", `{"repoName":"a/b"}`); err == nil || n.Load() != before {
		t.Fatal("call after close")
	}
}

func TestCallResultMarshalContract(t *testing.T) {
	for _, text := range []string{strings.Repeat("<", MaxResultTextBytes+1), strings.Repeat("\x01", MaxResultTextBytes), strings.Repeat("中", MaxResultTextBytes)} {
		result := Result{Source: strings.Repeat("SECRET", 100000), Text: text}
		b, err := json.Marshal(result)
		if err != nil || len(b) > MaxResultJSONBytes || bytes.Contains(b, []byte("SECRET")) {
			t.Fatal("modified result unbounded", len(b), err)
		}
		var decoded Result
		if json.Unmarshal(b, &decoded) != nil || decoded.Source != "DeepWiki" || len(decoded.Text) > MaxResultTextBytes || !utf8.ValidString(decoded.Text) ||
			decoded.Truncated != (len(text) > MaxResultTextBytes) {
			t.Fatal("modified result contract")
		}
	}
	for _, result := range []Result{
		{Text: "\x00"}, {Text: "\xff"}, {Error: "SECRET"}, {IsError: true}, {Error: "call_failed"},
	} {
		if _, err := json.Marshal(result); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatal("unsafe modified result serialized", err)
		}
	}
}
