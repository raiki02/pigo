package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"syscall"
	"time"

	"pigo/internal/deepseek"
)

// Failure is for operations known not to have run (preflight or open circuit).
func Failure(code, message, hint string) string {
	b, _ := json.Marshal(map[string]any{"error": message, "code": code, "hint": hint, "executed": false})
	return string(b)
}

// The only automatically replayable tool is the built-in file reader. In
// particular, a remote capability classification is NOT an idempotency contract.
func retryRead(ctx context.Context, read func() (any, error)) (any, error) {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		v, err := read()
		if attempt >= 2 || !(errors.Is(err, syscall.EINTR) || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.ESTALE)) {
			return v, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After((20 * time.Millisecond) << attempt):
		}
	}
}

// Inspect only the local envelope, never error-like strings in file contents,
// subprocess output or untrusted MCP text.
type Outcome struct {
	Error    string `json:"error"`
	Code     string `json:"code"`
	Status   string `json:"status"`
	IsError  bool   `json:"isError"`
	ExitCode int    `json:"exit_code"`
	TimedOut bool   `json:"timed_out"`
	Canceled bool   `json:"canceled"`
}

func (o Outcome) Failed() bool {
	return o.Error != "" || o.Status == "denied" || o.IsError || o.ExitCode != 0 || o.TimedOut || o.Canceled
}
func Inspect(raw string) Outcome {
	var o Outcome
	if json.Unmarshal([]byte(raw), &o) != nil {
		return Outcome{Error: "invalid_result"}
	}
	return o
}

var errEditMatch = errors.New("old_text must match exactly once")

func executionError(err error) string {
	code, hint := "execution_failed", "Check current state before correcting the request. Do not assume side effects were rolled back."
	switch {
	case errors.Is(err, errProtectedPolicy):
		return denied(errProtectedPolicy.Error())
	case errors.Is(err, fs.ErrNotExist):
		code, hint = "not_found", "Check the workspace-relative path before retrying."
	case errors.Is(err, fs.ErrPermission), errors.Is(err, ErrBusinessLocked):
		code, hint = "denied", "Stop and ask the user. Do not bypass this denial."
	case errors.Is(err, errEditMatch):
		code, hint = "edit_conflict", "Read the current file and supply a unique old_text including surrounding lines."
	}
	b, _ := json.Marshal(map[string]string{"error": err.Error(), "code": code, "hint": hint})
	return string(b)
}

// Breakers are owned by one workflow invocation (including one child). Distinct
// bad paths must not disable all reads. Transport failures affect a whole route.
type Breakers struct {
	failures map[string]int
}

const failureThreshold = 3

func (b *Breakers) Run(ctx context.Context, r *Registry, c deepseek.ToolCall) string {
	name := c.Function.Name
	key := callKey(c)
	if b.failures[name] >= failureThreshold {
		return Failure("circuit_open", "MCP route unavailable", "Remote execution may have occurred. Do not retry this route this turn. For independent investigation use available local read-only evidence, or report the blocker; never bypass permissions.")
	}
	if b.failures[key] >= failureThreshold {
		return Failure("circuit_open", "repeated tool failures", "Do not repeat this call this turn. Report the blocker or correct the input; never bypass permissions.")
	}
	raw := r.Execute(ctx, c)
	o := Inspect(raw)
	if b.failures == nil {
		b.failures = make(map[string]int)
	}
	if o.IsError && (o.Error == "call_failed" || o.Error == "invalid_result") {
		b.failures[name]++
	} else if o.Error == "" || o.IsError {
		delete(b.failures, name)
	}
	if o.Failed() {
		b.failures[key]++
	} else {
		delete(b.failures, key)
	}
	return raw
}

func callKey(c deepseek.ToolCall) string {
	// Hash canonical JSON rather than retaining possibly large arguments.
	d := json.NewDecoder(strings.NewReader(c.Function.Arguments))
	d.UseNumber()
	var obj any
	if d.Decode(&obj) != nil {
		obj = c.Function.Arguments
	}
	data, _ := json.Marshal(obj)
	sum := sha256.Sum256(data)
	return c.Function.Name + ":" + string(sum[:])
}
