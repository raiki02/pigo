package agent

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"pigo/internal/deepseek"
	"pigo/internal/session"
)

// MemoryStore is a single-child Log, not a recoverable session. It supports only
// direct execution; approval and compaction are deliberately unavailable.
type MemoryStore struct {
	messages       []deepseek.Message
	pending        []deepseek.ToolCall
	workflow       *session.Workflow
	executionStart int
}

var _ Log = (*MemoryStore)(nil)

func (ms *MemoryStore) Load() []deepseek.Message { return cloneContext(ms.messages) }
func (ms *MemoryStore) Pending() []deepseek.ToolCall {
	return append([]deepseek.ToolCall(nil), ms.pending...)
}

func (ms *MemoryStore) Append(m deepseek.Message) error {
	if !utf8.ValidString(m.Content) || strings.ContainsRune(m.Content, 0) ||
		!utf8.ValidString(m.ReasoningContent) || strings.ContainsRune(m.ReasoningContent, 0) ||
		m.Role != "assistant" && m.ReasoningContent != "" {
		return errors.New("invalid memory log text or reasoning")
	}
	var pending []deepseek.ToolCall
	if len(ms.pending) > 0 {
		if m.Role != "tool" || len(m.ToolCalls) != 0 || m.ToolCallID != ms.pending[0].ID {
			return errors.New("unpaired or out-of-order tool result")
		}
		pending = append([]deepseek.ToolCall(nil), ms.pending[1:]...)
	} else {
		if m.ToolCallID != "" {
			return errors.New("unexpected tool_call_id")
		}
		switch m.Role {
		case "system":
			if len(ms.messages) != 0 || len(m.ToolCalls) != 0 {
				return errors.New("invalid system message")
			}
		case "user":
			if len(ms.messages) == 0 || len(m.ToolCalls) != 0 {
				return errors.New("invalid user message")
			}
		case "assistant":
			if len(ms.messages) == 0 || len(m.ToolCalls) > 16 {
				return errors.New("invalid assistant message or too many tool calls")
			}
			seen := map[string]bool{}
			for _, call := range m.ToolCalls {
				var obj map[string]json.RawMessage
				if call.ID == "" || seen[call.ID] || call.Type != "function" || call.Function.Name == "" ||
					json.Unmarshal([]byte(call.Function.Arguments), &obj) != nil || obj == nil {
					return errors.New("invalid memory tool call")
				}
				seen[call.ID] = true
				pending = append(pending, call)
			}
		default:
			return errors.New("invalid role or orphan tool result")
		}
	}
	m = cloneContext([]deepseek.Message{m})[0]
	ms.messages = append(ms.messages, m)
	ms.pending = pending
	return nil
}

func (ms *MemoryStore) LatestWorkflow() *session.Workflow {
	if ms.workflow == nil {
		return nil
	}
	w := *ms.workflow // Plan is always nil in a child log.
	return &w
}

func (ms *MemoryStore) AppendWorkflow(w session.Workflow) error {
	if w.Version != session.WorkflowVersion || w.Mode != session.ModeExecute || w.Plan != nil || w.TaskID < 1 || len(ms.pending) != 0 {
		return errors.New("invalid child workflow or pending calls")
	}
	if w.UserMessage < 0 || w.UserMessage >= len(ms.messages) || ms.messages[w.UserMessage].Role != "user" {
		return errors.New("child workflow has no valid input")
	}
	for _, message := range ms.messages[w.UserMessage+1:] {
		if message.Role == "user" {
			return errors.New("child workflow input is superseded")
		}
	}
	old := ms.workflow
	if old == nil || old.TaskID != w.TaskID {
		next := 1
		if old != nil {
			if !workflowTerminal(old.Phase) || w.UserMessage <= old.UserMessage {
				return errors.New("previous child workflow has not terminated")
			}
			next = old.TaskID + 1
		}
		if w.TaskID != next || w.Phase != session.PhaseDirectExecuting || w.UserMessage != len(ms.messages)-1 {
			return errors.New("invalid child workflow start")
		}
		ms.executionStart = len(ms.messages)
	} else {
		if old.Phase != session.PhaseDirectExecuting || !workflowTerminal(w.Phase) || w.UserMessage != old.UserMessage {
			return errors.New("illegal child workflow transition")
		}
		if w.Phase == session.PhaseFinished {
			last := ms.messages[len(ms.messages)-1]
			if len(ms.messages) <= ms.executionStart || last.Role != "assistant" || len(last.ToolCalls) != 0 {
				return errors.New("child finish requires a final assistant without tools")
			}
		}
	}
	ms.workflow = &w
	return nil
}

func (ms *MemoryStore) LatestCompaction() *session.Compaction { return nil }
func (ms *MemoryStore) AppendCompaction(session.Compaction) error {
	return errors.New("child compaction is unavailable")
}
func (ms *MemoryStore) PlanText(session.PlanReference) (string, error) {
	return "", errors.New("child approval is unavailable")
}
