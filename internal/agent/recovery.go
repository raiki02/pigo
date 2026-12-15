package agent

import (
	"context"
	"errors"
	"time"

	"pigo/internal/deepseek"
	"pigo/internal/session"
	"pigo/internal/tools"
)

// Protocol validation has already established known names, object arguments,
// unique IDs and a complete stream. Do not execute even a valid sibling when
// another call is rejected, especially a write before an invalid edit.
func (a *Agent) preflight(calls []deepseek.ToolCall) (bool, []string) {
	var rejected []string
	proposal := false
	for i, c := range calls {
		var err error
		if c.Function.Name == "propose_plan" {
			proposal = true
			if len(calls) != 1 {
				err = errors.New("propose_plan must be the only call")
			} else {
				_, err = session.ParsePlanArguments(c.Function.Arguments)
			}
		} else {
			err = a.Tools.Validate(c)
		}
		if err != nil {
			if rejected == nil {
				rejected = make([]string, len(calls))
			}
			rejected[i] = tools.Failure("invalid_call", reportPrefix(err.Error(), 512), "Check tool schema and correct the request. No call in this batch ran.")
		}
	}
	for i, s := range rejected {
		if s == "" {
			rejected[i] = tools.Failure("batch_rejected", "another call failed validation", "Nothing ran. Correct the invalid call before resubmitting this batch.")
		}
	}
	return proposal && rejected == nil, rejected
}

func waitForRetry(ctx context.Context, err *deepseek.TransientError, attempt int) error {
	delay := max((250*time.Millisecond)<<attempt, err.RetryAfter)
	// Respect longer Retry-After by stopping instead of retrying too early.
	if delay > 5*time.Second {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

// The provider's token limit can be smaller than the byte threshold. Require a
// smaller candidate than the actual rejected request, even on the first step
// (where the workflow reference was not yet duplicated in the request).
func (a *Agent) reactiveContext(ctx context.Context, w session.Workflow, rejected []deepseek.Message, defs []deepseek.ToolDefinition) ([]deepseek.Message, error) {
	extras, err := a.workflowExtras(w, defs)
	if err != nil {
		return nil, err
	}
	b, err := serializedBudget(rejected, defs)
	if err != nil {
		return nil, err
	}
	target := min(a.Compaction.TargetBytes, b.totalBytes()-1)
	view, err := a.autoCompact(ctx, nil, defs, target, extras)
	if err != nil {
		return nil, errors.Join(deepseek.ErrContextLength, err)
	}
	if view == nil {
		return nil, deepseek.ErrContextLength
	}
	return view, nil
}
