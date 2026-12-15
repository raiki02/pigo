package deepseek

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"pigo/internal/config"
)

const MaxEvent = 1 << 20
const MaxResponse = 4 << 20

// Only pre-stream HTTP errors are recoverable. Never infer a retry from an
// arbitrary error string or an interrupted stream that has emitted text.
var ErrContextLength = errors.New("model context length exceeded")

type TransientError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *TransientError) Error() string { return fmt.Sprintf("HTTP %d", e.Status) }

func apiFailure(status int, body []byte, after string) error {
	switch status {
	case 400, 422:
		if isMissingReasoning(body) {
			return ErrMissingReasoning
		}
		var envelope struct {
			Error struct{ Code, Message string }
		}
		if json.Unmarshal(body, &envelope) == nil {
			e := envelope.Error
			msg := strings.ToLower(e.Message)
			if e.Code == "context_length_exceeded" || e.Code == "prompt_too_long" ||
				strings.Contains(msg, "maximum context length") || strings.Contains(msg, "prompt is too long") || strings.Contains(msg, "context length exceeded") {
				return ErrContextLength
			}
		}
	case 429, 500, 502, 503, 504:
		var delay time.Duration
		if seconds, err := strconv.ParseUint(after, 10, 32); err == nil {
			delay = time.Duration(seconds) * time.Second
		} else if until, err := http.ParseTime(after); err == nil {
			delay = time.Until(until)
		}
		return &TransientError{Status: status, RetryAfter: delay}
	}
	return fmt.Errorf("HTTP %d", status)
}

// ErrMissingReasoning contains no server text or historical message data.
var ErrMissingReasoning = errors.New("historical assistant reasoning content is missing")

var missingReasoning = regexp.MustCompile(
	`\breasoning_content\b(?: field)?(?: (?:is|was))? (?:required|missing|absent|not (?:provided|present|found)|must (?:be (?:provided|present|included|non-empty|nonempty)|not be empty)|cannot be empty)\b` +
		`|\b(?:missing|required|absent)(?: field:?)? (?:the )?reasoning_content\b` +
		`|\bmust (?:include|contain|provide|have) (?:the )?reasoning_content\b`)

func isMissingReasoning(body []byte) bool {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(body, &envelope) != nil {
		return false
	}
	var apiError map[string]json.RawMessage
	if json.Unmarshal(envelope["error"], &apiError) != nil {
		return false
	}
	var message string
	if json.Unmarshal(apiError["message"], &message) != nil {
		return false
	}
	// Match an explicit missing-field phrase, not an unrelated "required"
	// elsewhere in the error or a type constraint ("must be a string").
	message = strings.NewReplacer("`", "", `"`, "", "'", "").Replace(strings.ToLower(message))
	return missingReasoning.MatchString(strings.Join(strings.Fields(message), " "))
}

type Client struct {
	base, key, model string
	timeout          time.Duration
	http             *http.Client
}

func NewClient(base, key, model string, timeout time.Duration) (*Client, error) {
	if err := config.ValidateURL(base); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	// Reject all redirects: no authentication can leave the original endpoint.
	h := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") }}
	return &Client{strings.TrimRight(base, "/"), key, model, timeout, h}, nil
}

func (c *Client) Stream(ctx context.Context, messages []Message, defs []ToolDefinition, options StreamOptions) (Response, error) {
	if options.Thinking != "enabled" && options.Thinking != "disabled" {
		return Response{}, errors.New("thinking must be enabled or disabled")
	}
	// encoding/json replaces invalid UTF-8, so validate before marshaling.
	for _, m := range messages {
		if err := validateReasoning(m.ReasoningContent); err != nil {
			return Response{}, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	b, err := json.Marshal(Request{Model: c.model, Messages: messages, Tools: defs, Stream: true, Thinking: Thinking{Type: options.Thinking}})
	if err != nil {
		return Response{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return Response{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return Response{}, errors.New(strings.ReplaceAll(err.Error(), c.key, "[redacted]"))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		if readErr != nil {
			body = nil
		}
		// Never expose API error bodies, which can echo user or session data.
		return Response{}, apiFailure(resp.StatusCode, body, resp.Header.Get("Retry-After"))
	}
	r, err := parseSSE(resp.Body, defs, options)
	if err != nil {
		return Response{}, errors.New(strings.ReplaceAll(err.Error(), c.key, "[redacted]"))
	}
	return r, nil
}

type streamChunk struct {
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int          `json:"index"`
				ID       string       `json:"id"`
				Type     string       `json:"type"`
				Function FunctionCall `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		Finish *string `json:"finish_reason"`
	} `json:"choices"`
}

func parseSSE(reader io.Reader, defs []ToolDefinition, options StreamOptions) (Response, error) {
	r := Response{Message: Message{Role: "assistant"}}
	calls := map[int]*ToolCall{}
	finished, done := false, false
	total := 0
	data := []string{}
	eventSize := 0
	dispatch := func() error {
		if len(data) == 0 {
			return nil
		}
		payload := strings.Join(data, "\n")
		if payload == "[DONE]" {
			if !finished {
				return errors.New("DONE before finish reason")
			}
			done = true
			return nil
		}
		// Unmarshal silently replaces invalid UTF-8 in JSON strings.
		// Reject the original event before that information is lost.
		if !utf8.ValidString(payload) {
			return errors.New("SSE JSON is not UTF-8")
		}
		var chunk streamChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return fmt.Errorf("invalid SSE JSON: %w", err)
		}
		if len(chunk.Error) != 0 && string(chunk.Error) != "null" {
			return errors.New("API error in SSE stream")
		}
		if len(chunk.Choices) == 0 {
			return nil
		}
		if finished || len(chunk.Choices) != 1 || chunk.Choices[0].Index != 0 {
			return errors.New("unexpected choices after finish or multiple choices")
		}
		ch := chunk.Choices[0]
		if ch.Delta.Role != "" && ch.Delta.Role != "assistant" {
			return errors.New("invalid delta role")
		}
		r.Message.ReasoningContent += ch.Delta.ReasoningContent
		if options.Reasoning != nil && ch.Delta.ReasoningContent != "" {
			options.Reasoning(ch.Delta.ReasoningContent)
		}
		r.Message.Content += ch.Delta.Content
		if options.Text != nil && ch.Delta.Content != "" {
			options.Text(ch.Delta.Content)
		}
		for _, d := range ch.Delta.ToolCalls {
			if d.Index < 0 || d.Index >= 16 {
				return errors.New("tool index exceeds limit")
			}
			c := calls[d.Index]
			if c == nil {
				c = &ToolCall{}
				calls[d.Index] = c
			}
			if d.Type != "" {
				if c.Type != "" && c.Type != d.Type {
					return errors.New("conflicting tool type")
				}
				c.Type = d.Type
			}
			c.ID += d.ID
			c.Function.Name += d.Function.Name
			c.Function.Arguments += d.Function.Arguments
		}
		if ch.Finish != nil {
			r.FinishReason = *ch.Finish
			finished = true
		}
		return nil
	}
	br := bufio.NewReaderSize(reader, 32<<10)
	var line []byte
	for !done {
		part, err := br.ReadSlice('\n')
		total += len(part)
		eventSize += len(part)
		if total > MaxResponse || eventSize > MaxEvent {
			return Response{}, errors.New("SSE size limit exceeded")
		}
		line = append(line, part...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if err == io.EOF {
				return Response{}, errors.New("SSE ended without DONE")
			}
			return Response{}, err
		}
		s := strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")
		line = nil
		if s == "" {
			if err := dispatch(); err != nil {
				return Response{}, err
			}
			data = nil
			eventSize = 0
		} else if strings.HasPrefix(s, "data:") {
			v := strings.TrimPrefix(s, "data:")
			v = strings.TrimPrefix(v, " ")
			data = append(data, v)
		}
	}
	for i := 0; i < len(calls); i++ {
		c := calls[i]
		if c == nil {
			return Response{}, errors.New("noncontiguous tool indexes")
		}
		r.Message.ToolCalls = append(r.Message.ToolCalls, *c)
	}
	if err := ValidateResponse(r, defs); err != nil {
		return Response{}, err
	}
	return r, nil
}
