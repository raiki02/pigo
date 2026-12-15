package agent

import (
	"encoding/json"

	"pigo/internal/deepseek"
	"pigo/internal/tools"
)

const (
	toolPayloadBudget = 192 << 10
	microMinBytes     = 512
	keepRecent        = 3
)

// Only transform the request copy. Budget the large text fields after both
// JSON encodings (result object inside a chat string). Keep exit codes, error
// classifications, tool_call_id and plan/approval records intact.
func projectResults(view []deepseek.Message, micro bool) {
	remaining, recent := toolPayloadBudget, 0
	// The model hasn't seen any result in the newest batch yet. Reserve a
	// fair share for each sibling rather than clearing the first reads when
	// a single response requests many files. Ignore trailing task references.
	newestStart, newestEnd := len(view), len(view)
	for i := len(view) - 1; i >= 0; i-- {
		if view[i].Role == "assistant" {
			newestStart = i + 1
			newestEnd = newestStart + len(view[i].ToolCalls)
			break
		}
	}
	for i := len(view) - 1; i >= 0; i-- {
		m := &view[i]
		if m.Role != "tool" {
			continue
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal([]byte(m.Content), &fields) != nil {
			continue
		}
		key := "content"
		if fields["output"] != nil {
			key = "output"
		} else if fields["text"] != nil {
			key = "text"
		}
		var text string
		if json.Unmarshal(fields[key], &text) != nil || text == "" {
			continue
		}
		clear := false
		if !tools.Inspect(m.Content).Failed() {
			clear = micro && i < newestStart && recent >= keepRecent && len(text) > microMinBytes
			recent++
		}
		limit := remaining
		if i >= newestStart && i < newestEnd {
			limit = remaining / (i - newestStart + 1)
		}
		if clear {
			limit = 0
		}
		preview, used := fitPayload(text, limit)
		remaining -= used
		if len(preview) == len(text) {
			continue
		}
		fields[key], _ = json.Marshal(preview)
		fields["truncated"] = json.RawMessage("true")
		reason := "tool_budget"
		if clear {
			reason = "microcompact"
		}
		fields["omitted_by"], _ = json.Marshal(reason)
		fields["original_bytes"], _ = json.Marshal(len(text))
		raw, _ := json.Marshal(fields)
		m.Content = string(raw)
	}
}

func fitPayload(text string, limit int) (string, int) {
	// Each UTF-8 rune contributes independently to JSON escaping. Search the
	// serialized prefix, not the decoded length, and never split a rune.
	size := func(s string) int {
		if len(s) == 0 {
			return 0
		}
		inner, _ := json.Marshal(s)
		outer, _ := json.Marshal(string(inner))
		return len(outer)
	}
	if limit <= 0 {
		return "", 0
	}
	if len(text) <= limit {
		if n := size(text); n <= limit {
			return text, n
		}
	}
	lo, hi := 0, min(limit, len(text))
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if size(reportPrefix(text, mid)) <= limit {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	s := reportPrefix(text, lo)
	return s, size(s)
}
