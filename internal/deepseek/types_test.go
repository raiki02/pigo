package deepseek

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestProtocol(t *testing.T) {
	m := Message{Role: "tool", Content: `{"ok":true}`, ToolCallID: "call1"}
	b, err := json.Marshal(Request{Model: "test", Messages: []Message{m}, Stream: true, Thinking: Thinking{Type: "disabled"}})
	if err != nil || !strings.Contains(string(b), `"tool_call_id":"call1"`) || !strings.Contains(string(b), `"type":"disabled"`) {
		t.Fatal(string(b), err)
	}
	var r Request
	if err = json.Unmarshal(b, &r); err != nil || r.Messages[0].ToolCallID != m.ToolCallID {
		t.Fatal(err)
	}
}

func TestBatchLimitsAndFinishes(t *testing.T) {
	r := Response{Message: Message{Role: "assistant"}, FinishReason: "tool_calls"}
	for i := 0; i < 16; i++ {
		r.Message.ToolCalls = append(r.Message.ToolCalls, ToolCall{ID: fmt.Sprint(i), Type: "function", Function: FunctionCall{Name: "read", Arguments: "{}"}})
	}
	if err := ValidateResponse(r, testDefs); err != nil {
		t.Fatal(err)
	}
	r.Message.ToolCalls = append(r.Message.ToolCalls, ToolCall{ID: "17", Type: "function", Function: FunctionCall{Name: "read", Arguments: "{}"}})
	if err := ValidateResponse(r, testDefs); err == nil {
		t.Fatal("call limit")
	}
	for _, finish := range []string{"length", "content_filter", "insufficient_system_resource", "aborted", "tool_calls"} {
		if err := ValidateResponse(Response{Message: Message{Role: "assistant"}, FinishReason: finish}, nil); err == nil {
			t.Fatal(finish)
		}
	}
	if _, err := parseSSE(strings.NewReader("data: {\"error\":{\"message\":\"bad\"}}\n\n"+stopStream), nil, nil); err == nil {
		t.Fatal("stream error")
	}
}
