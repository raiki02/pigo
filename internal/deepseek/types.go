package deepseek

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}
type Message struct {
	Role             string     `json:"role"`
	Content          string     `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
}
type FunctionDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}
type ToolDefinition struct {
	Type     string             `json:"type"`
	Function FunctionDefinition `json:"function"`
}
type Thinking struct {
	Type string `json:"type"`
}
type Request struct {
	Model    string           `json:"model"`
	Messages []Message        `json:"messages"`
	Tools    []ToolDefinition `json:"tools,omitempty"`
	Stream   bool             `json:"stream"`
	Thinking Thinking         `json:"thinking"`
}
type Response struct {
	Message      Message
	FinishReason string
}

type StreamOptions struct {
	Thinking  string // enabled or disabled; callers must specify explicitly.
	Text      func(string)
	Reasoning func(string)
}

func validateReasoning(reasoning string) error {
	if !utf8.ValidString(reasoning) || strings.ContainsRune(reasoning, 0) {
		return errors.New("reasoning content must be UTF-8 without NUL")
	}
	return nil
}

// ValidateResponse rejects an entire invalid batch before any side effect.
func ValidateResponse(r Response, defs []ToolDefinition) error {
	if r.Message.Role != "assistant" {
		return errors.New("response is not assistant")
	}
	if err := validateReasoning(r.Message.ReasoningContent); err != nil {
		return err
	}
	if r.FinishReason != "stop" && r.FinishReason != "tool_calls" {
		return fmt.Errorf("abnormal finish reason: %s", r.FinishReason)
	}
	calls := r.Message.ToolCalls
	if (r.FinishReason == "tool_calls") != (len(calls) > 0) || len(calls) > 16 {
		return errors.New("finish reason/tool call mismatch or too many calls")
	}
	known := map[string]bool{}
	for _, d := range defs {
		known[d.Function.Name] = true
	}
	ids := map[string]bool{}
	for _, c := range calls {
		if c.ID == "" {
			return errors.New("tool call has empty id")
		}
		if ids[c.ID] {
			return fmt.Errorf("duplicate tool call id: %s", c.ID)
		}
		if c.Type != "function" {
			return fmt.Errorf("invalid tool call type: %s", c.Type)
		}
		if !known[c.Function.Name] {
			return fmt.Errorf("unknown tool call: %s", c.Function.Name)
		}
		ids[c.ID] = true
		var obj map[string]json.RawMessage
		if json.Unmarshal([]byte(c.Function.Arguments), &obj) != nil || obj == nil {
			return errors.New("tool arguments must be a JSON object")
		}
	}
	return nil
}
