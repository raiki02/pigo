package deepseek

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var testDefs = []ToolDefinition{{Type: "function", Function: FunctionDefinition{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}}

const stopStream = ": heartbeat\r\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"你好\"},\"finish_reason\":null}]}\r\n\r\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{}}\n\ndata: [DONE]\n\n"

func TestHTTP(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer fake" || r.Method != "POST" {
			t.Error("request")
		}
		var req Request
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Thinking.Type != "disabled" || !req.Stream || len(req.Tools) != 1 {
			t.Error("body")
		}
		for _, b := range []byte(stopStream) {
			_, _ = w.Write([]byte{b})
			w.(http.Flusher).Flush()
		}
	}))
	defer s.Close()
	c, _ := NewClient(s.URL, "fake", "test", time.Second)
	var text string
	r, err := c.Stream(context.Background(), nil, testDefs, func(s string) { text += s })
	if err != nil || r.Message.Content != "你好" || text != "你好" {
		t.Fatal(r, err)
	}
}

func TestSSECalls(t *testing.T) {
	stream := "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"b\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"{\"}},{\"index\":0,\"id\":\"a\",\"type\":\"function\",\"function\":{\"name\":\"re\",\"arguments\":\"{\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"ad\",\"arguments\":\"}\"}},{\"index\":1,\"function\":{\"arguments\":\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"
	r, err := parseSSE(strings.NewReader(stream), testDefs, nil)
	if err != nil || len(r.Message.ToolCalls) != 2 || r.Message.ToolCalls[0].ID != "a" {
		t.Fatal(r, err)
	}
	for _, bad := range []string{strings.ReplaceAll(stream, `"id":"b"`, `"id":"a"`), strings.ReplaceAll(stream, `"name":"read"`, `"name":"unknown"`), strings.ReplaceAll(stream, "[DONE]", ""), strings.ReplaceAll(stopStream, `"stop"`, `"length"`), "data: " + strings.Repeat("x", MaxEvent) + "\n\n", strings.ReplaceAll(stream, `"arguments":"}"`, `"arguments":"bad"`)} {
		if r, err := parseSSE(strings.NewReader(bad), testDefs, nil); err == nil || len(r.Message.ToolCalls) > 0 {
			t.Fatal("accepted invalid stream")
		}
	}
	multiline := "data: {\"choices\":\ndata: [{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	if _, err := parseSSE(strings.NewReader(multiline), nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := parseSSE(strings.NewReader(strings.Repeat(": "+strings.Repeat("x", 1000)+"\n\n", 5000)), nil, nil); err == nil {
		t.Fatal("cumulative limit")
	}
}

func TestErrorsRedirectCancel(t *testing.T) {
	for _, status := range []int{401, 307} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "http://example.com")
			w.WriteHeader(status)
			fmt.Fprint(w, "fake")
		}))
		c, _ := NewClient(s.URL, "fake", "m", time.Second)
		_, err := c.Stream(context.Background(), nil, nil, nil)
		s.Close()
		if err == nil || strings.Contains(err.Error(), "fake") {
			t.Fatal(err)
		}
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(100 * time.Millisecond):
		}
	}))
	defer s.Close()
	c, _ := NewClient(s.URL, "fake", "m", 20*time.Millisecond)
	if _, err := c.Stream(context.Background(), nil, nil, nil); err == nil {
		t.Fatal("timeout")
	}
	if _, err := NewClient("http://example.com", "fake", "m", 0); err == nil {
		t.Fatal("http")
	}
}
