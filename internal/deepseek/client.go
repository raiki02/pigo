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
	"strings"
	"time"

	"pigo/internal/config"
)

const MaxEvent = 1 << 20
const MaxResponse = 4 << 20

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

func (c *Client) Stream(ctx context.Context, messages []Message, defs []ToolDefinition, text func(string)) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	b, err := json.Marshal(Request{Model: c.model, Messages: messages, Tools: defs, Stream: true, Thinking: Thinking{Type: "disabled"}})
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
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		return Response{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.ReplaceAll(string(body), c.key, "[redacted]"))
	}
	r, err := parseSSE(resp.Body, defs, text)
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
			Role      string `json:"role"`
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int          `json:"index"`
				ID       string       `json:"id"`
				Type     string       `json:"type"`
				Function FunctionCall `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		Finish *string `json:"finish_reason"`
	} `json:"choices"`
}

func parseSSE(reader io.Reader, defs []ToolDefinition, text func(string)) (Response, error) {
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
		r.Message.Content += ch.Delta.Content
		if text != nil && ch.Delta.Content != "" {
			text(ch.Delta.Content)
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
