package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"pigo/internal/agent"
	"pigo/internal/config"
	"pigo/internal/deepseek"
	"pigo/internal/mcp"
	"pigo/internal/session"
	"pigo/internal/tools"
)

func main() {
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	code := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv, signals)
	signal.Stop(signals)
	os.Exit(code)
}

type inputResult struct {
	line string
	err  error
}
type inputReader struct{ results <-chan inputResult }

// A single reader owns stdin for both prompts and confirmations. The bounded
// goroutine can remain blocked on terminal Read until process exit after a signal.
func newInput(ctx context.Context, in io.Reader) *inputReader {
	ch := make(chan inputResult)
	go func() {
		defer close(ch)
		b := bufio.NewReaderSize(in, 32<<10)
		for {
			line, err := readLine(b)
			select {
			case ch <- inputResult{line, err}:
			case <-ctx.Done():
				return
			}
			if err != nil && !errors.Is(err, errInputLimit) {
				return
			}
		}
	}()
	return &inputReader{ch}
}

var errInputLimit = errors.New("input exceeds 64 KiB")

func readLine(b *bufio.Reader) (string, error) {
	var data []byte
	tooLong := false
	for {
		part, err := b.ReadSlice('\n')
		if !tooLong {
			if len(data)+len(part) > agent.MaxInput+2 {
				tooLong = true
				data = nil
			} else {
				data = append(data, part...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil && err != io.EOF {
			return "", err
		}
		line := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
		if tooLong || len(line) > agent.MaxInput {
			return "", errInputLimit
		}
		if err == io.EOF && len(data) == 0 {
			return "", io.EOF
		}
		return line, nil
	}
}
func (r *inputReader) next(ctx context.Context) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case v, ok := <-r.results:
		if !ok {
			return "", io.EOF
		}
		return v.line, v.err
	}
}

type signalState struct {
	mu         sync.Mutex
	active     context.CancelFunc
	rootCancel context.CancelFunc
}

func (s *signalState) begin(root context.Context) (context.Context, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithCancel(root)
	s.active = cancel
	return ctx, func() { s.mu.Lock(); s.active = nil; cancel(); s.mu.Unlock() }
}
func (s *signalState) handle(sig os.Signal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sig == syscall.SIGTERM || s.active == nil {
		s.rootCancel()
		return
	}
	s.active()
}

func run(args []string, in io.Reader, out, errout io.Writer, getenv func(string) string, signals <-chan os.Signal) int {
	return runWithDeepWikiFactory(args, in, out, errout, getenv, signals, func(timeout time.Duration) DeepWikiLifecycle {
		return mcp.NewDeepWiki(timeout)
	})
}

// The CLI uses only the fixed DeepWiki lifecycle. Injection is package-private;
// production has no endpoint/transport option and disabled runs never construct it.
type DeepWikiLifecycle interface {
	tools.DeepWikiClient
	Initialize(context.Context) error
	Close(context.Context) error
}

func runWithDeepWikiFactory(args []string, in io.Reader, out, errout io.Writer, getenv func(string) string, signals <-chan os.Signal, factory func(time.Duration) DeepWikiLifecycle) int {
	c, err := config.Parse(args, getenv)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(out, "Pigo: -workdir DIR -prompt TEXT -session FILE -mode auto|plan|execute -model NAME -base-url URL -yes -max-steps N -request-timeout 120s -bash-timeout 60s")
		fmt.Fprintln(out, workflowHelp)
		fmt.Fprintln(out, compactionHelp)
		fmt.Fprintln(out, deepWikiHelp)
		return 0
	}
	if err != nil {
		fmt.Fprintln(errout, err)
		return 2
	}
	store, err := session.Open(c.Session, c.Workdir, c.Model)
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	defer store.Close()
	for _, w := range store.Warnings {
		fmt.Fprintln(errout, w)
	}
	fmt.Fprintln(errout, "Session:", store.Path)
	root, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()
	state := &signalState{rootCancel: rootCancel}
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case sig, ok := <-signals:
				if !ok {
					return
				}
				state.handle(sig)
			}
		}
	}()
	var input *inputReader
	var registry *tools.Registry
	auth := func(ctx context.Context, call deepseek.ToolCall) bool {
		if c.Yes {
			return true
		}
		if c.Prompt != "" {
			return false
		}
		if _, remote := registry.RemoteTool(call.Function.Name); remote {
			fmt.Fprintf(errout, "\nAllow %s sending to DeepWiki: %s? [y/N] ", call.Function.Name, deepWikiArgumentsDisplay(call.Function.Arguments))
		} else {
			fmt.Fprintf(errout, "\nAllow %s %s? [y/N] ", call.Function.Name, call.Function.Arguments)
		}
		answer, err := input.next(ctx)
		return err == nil && (strings.EqualFold(strings.TrimSpace(answer), "y") || strings.EqualFold(strings.TrimSpace(answer), "yes"))
	}
	registry, err = tools.New(c.Workdir, c.BashTimeout, auth)
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	// Every exit, including constructor/protection failures, closes permission.
	defer registry.SetBusinessAllowed(false)
	if err == nil {
		err = registry.ProtectSession(store.Path)
	}
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	if c.DeepWiki {
		fmt.Fprintln(errout, "DeepWiki enabled: initializing public metadata only (no project/source/repository/question sent); plan mode discovers metadata but exposes no remote tools.")
		remote := factory(c.DeepWikiTimeout)
		if remote == nil {
			fmt.Fprintln(errout, "DeepWiki initialization stopped: initialization_failed")
			return 1
		}
		// Register cleanup before Initialize: failed discovery may own a session.
		// A canceled root must not prevent bounded, non-replaying DELETE cleanup.
		defer func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := remote.Close(closeCtx); err != nil {
				fmt.Fprintln(errout, "DeepWiki cleanup warning:", deepWikiFailureCategory(err, "cleanup_failed"))
			}
		}()
		initCtx, cancel := context.WithTimeout(root, c.DeepWikiTimeout)
		err := remote.Initialize(initCtx)
		cancel()
		if err == nil {
			err = root.Err()
		}
		if err != nil {
			fmt.Fprintln(errout, "DeepWiki initialization stopped:", deepWikiFailureCategory(err, "initialization_failed"))
			return 1
		}
		if err := registry.SetDeepWiki(remote); err != nil {
			fmt.Fprintln(errout, "DeepWiki initialization stopped: invalid_metadata")
			return 1
		}
	}
	model := c.Model
	if c.Session != "" {
		model = store.Metadata.Model
	}
	client, err := deepseek.NewClient(c.BaseURL, c.APIKey, model, c.RequestTimeout)
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	// Recovery also validates plans. Classify invalid awaiting references before
	// construction so arbitrary PlanText errors never reach terminal output.
	registry.SetBusinessAllowed(false)
	if _, _, err := awaitingPlanText(store); err != nil {
		fmt.Fprintln(errout, turnStopReason(err))
		return 1
	}
	a, err := agent.NewWithMode(client, registry, store, c.MaxSteps, session.Mode(c.Mode), agent.CompactionOptions{
		Auto: c.AutoCompact, TriggerBytes: c.CompactTrigger, TargetBytes: c.CompactTarget,
	})
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	a.Text = func(s string) { fmt.Fprint(out, terminalPlanText(s)) }
	compactionStarted, compactionFailed := false, false
	a.CompactionEvent = func(event agent.CompactionEvent) {
		compactionStarted = true
		if event.State == "failure" {
			compactionFailed = true
		}
		fmt.Fprintf(errout, "[compact %s] bytes %d -> %d; covered messages %d; through message %d; summary requests %d\n",
			event.State, event.BeforeBytes, event.AfterBytes, event.CoveredMessages, event.ThroughMessage, event.Requests)
		if event.State == "begin" {
			fmt.Fprintln(errout, "Compaction summary requests incur additional model API costs; no tool approval is required.")
		}
	}
	a.ToolEvent = func(call deepseek.ToolCall, result string) {
		if _, remote := registry.RemoteTool(call.Function.Name); remote {
			if result == "" {
				fmt.Fprintf(errout, "\n[tool %s]\n", call.Function.Name)
			} else if category := deepWikiResultCategory(result); category != "" {
				fmt.Fprintf(errout, "[tool %s result] %s\n", call.Function.Name, category)
			}
			return
		}
		if result == "" {
			fmt.Fprintf(errout, "\n[tool %s]\n", call.Function.Name)
		} else if strings.Contains(result, `"error"`) {
			fmt.Fprintf(errout, "[tool %s result] %s\n", call.Function.Name, result)
		}
	}
	pauseNotice := func() error {
		if err := displayAwaitingPlan(a, errout); err != nil {
			return err
		}
		if w := a.LatestWorkflow(); w != nil && w.Phase == session.PhaseAwaitingApproval {
			fmt.Fprintf(errout, "Plan awaiting approval. Resume with -session %q and enter /execute to approve only this task; -yes does not approve plans.\n", store.Path)
		}
		return nil
	}
	if err := pauseNotice(); err != nil {
		fmt.Fprintln(errout, turnStopReason(err))
		return 1
	}
	// Do not even start reading recovered approval input until the plan is shown.
	input = newInput(root, in)
	turn := func(prompt string, execute bool) error {
		ctx, end := state.begin(root)
		defer end()
		compactionStarted, compactionFailed = false, false
		var err error
		if execute {
			err = executePlan(ctx, a)
		} else {
			err = a.RunTurn(ctx, prompt)
		}
		fmt.Fprintln(out)
		if err != nil {
			if errors.Is(err, agent.ErrHook) || errors.Is(err, agent.ErrSessionPersistence) || errors.Is(err, errInvalidPlan) {
				fmt.Fprintln(errout, "Turn stopped:", turnStopReason(err))
			} else if compactionFailed {
				// A wrapped summary/model error may contain historical data.
				fmt.Fprintln(errout, "Turn stopped:", compactionStopReason(err))
			} else {
				fmt.Fprintln(errout, "Turn stopped:", boundedTerminalString(err.Error()))
			}
		}
		if noticeErr := pauseNotice(); noticeErr != nil {
			fmt.Fprintln(errout, turnStopReason(noticeErr))
			return noticeErr
		}
		return err
	}
	if c.Prompt != "" {
		if err := turn(c.Prompt, false); err != nil {
			return 1
		}
		return 0
	}
	fmt.Fprintln(errout, "Pigo interactive: /help, /mode, /plan, /execute, /compact, /exit. Ctrl+C cancels an active turn or compaction; at idle it exits.")
	fmt.Fprintln(errout, workflowHelp)
	fmt.Fprintln(errout, compactionHelp)
	for {
		fmt.Fprint(errout, "> ")
		line, err := input.next(root)
		if err == io.EOF || errors.Is(err, context.Canceled) {
			return 0
		}
		if err != nil {
			fmt.Fprintln(errout, err)
			if errors.Is(err, errInputLimit) {
				continue
			}
			return 1
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "/mode", "/plan":
			if fields[0] == "/mode" && len(fields) == 1 {
				phase := "ready"
				if w := a.LatestWorkflow(); w != nil {
					phase = string(w.Phase)
				}
				fmt.Fprintf(out, "mode=%s phase=%s\n", a.Mode(), phase)
				continue
			}
			mode := session.ModePlan
			if fields[0] == "/mode" {
				if len(fields) != 2 {
					fmt.Fprintln(errout, "Usage: /mode [auto|plan|execute]")
					continue
				}
				mode = session.Mode(fields[1])
			} else if len(fields) != 1 {
				fmt.Fprintln(errout, "Usage: /plan")
				continue
			}
			if err := a.SetMode(mode); err != nil {
				fmt.Fprintln(errout, "Mode stopped:", turnStopReason(err))
				if errors.Is(err, agent.ErrSessionPersistence) {
					return 1
				}
			} else {
				fmt.Fprintf(out, "mode=%s; waiting for a new task\n", a.Mode())
			}
			continue
		case "/execute", "/help", "/compact", "/exit":
			if len(fields) != 1 {
				fmt.Fprintf(errout, "Usage: %s\n", fields[0])
				continue
			}
		default:
			if strings.HasPrefix(fields[0], "/") {
				fmt.Fprintln(errout, "Unknown command; use /help")
				continue
			}
		}
		switch fields[0] {
		case "/exit":
			return 0
		case "/help":
			fmt.Fprintln(out, "Enter a coding task. /exit quits; /help shows help. write/edit/bash require approval unless -yes. Bash is not a sandbox.")
			fmt.Fprintln(out, workflowHelp)
			fmt.Fprintln(out, compactionHelp)
			fmt.Fprintln(out, deepWikiHelp)
			continue
		case "/compact":
			ctx, end := state.begin(root)
			compactionStarted, compactionFailed = false, false
			err := a.Compact(ctx)
			end()
			if err != nil {
				fmt.Fprintln(errout, "Compaction stopped:", compactionStopReason(err))
				if errors.Is(err, agent.ErrSessionPersistence) {
					return 1
				}
			} else if !compactionStarted {
				fmt.Fprintln(errout, "Compaction no-op: no new completed history to compact; no summary request or additional model cost.")
			}
			if root.Err() != nil {
				return 0
			}
			continue
		}
		if err := turn(line, fields[0] == "/execute"); err != nil {
			// Disk errors poison this store; never continue to perform side effects.
			if errors.Is(err, agent.ErrSessionPersistence) || errors.Is(err, errInvalidPlan) {
				return 1
			}
		}
		if root.Err() != nil {
			return 0
		}
	}
}

const deepWikiHelp = `-deepwiki=false (default): no DeepWiki client or network. -deepwiki enables fixed public DeepWiki MCP metadata discovery at startup.
-deepwiki-timeout 60s: independent initialization/request timeout, >0 and <=300s; exit cleanup is bounded to 3s.
Metadata discovery sends no project source, repository or question; even plan mode discovers metadata but exposes no remote tools.
In auto/execute every tools/call requires ordinary authorization showing repoName/question sent to DeepWiki; -prompt without -yes denies calls.
-yes skips ordinary authorization only, never plan/await locks or plan approval. Remote results/history are persisted in the session and sent to DeepSeek (including summaries).
Connection settings come only from current flags, not restored history. Cancellation may leave remote execution uncertain; calls are never replayed or retried.`

func deepWikiFailureCategory(err error, fallback string) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return fallback
	}
}

// Decode only expected fields; never show raw arguments, controls or metadata.
func deepWikiArgumentsDisplay(raw string) string {
	var fields struct {
		RepoName json.RawMessage `json:"repoName"`
		Question *string         `json:"question"`
	}
	if len(raw) > 32<<10 || json.Unmarshal([]byte(raw), &fields) != nil {
		return "invalid_arguments"
	}
	var repo string
	var repos []string
	display := "repoName="
	if json.Unmarshal(fields.RepoName, &repo) == nil {
		display += boundedTerminalString(repo)
	} else if json.Unmarshal(fields.RepoName, &repos) == nil && len(repos) <= 10 {
		var safe []string
		for _, repo := range repos {
			safe = append(safe, boundedTerminalString(repo))
		}
		display += "[" + strings.Join(safe, ", ") + "]"
	} else {
		return "invalid_arguments"
	}
	if fields.Question != nil {
		display += " question=" + boundedTerminalString(*fields.Question)
	}
	return display
}

// Bound escaped output, not input bytes; escape LF too to prevent prompt spoofing.
func boundedTerminalString(text string) string {
	var safe strings.Builder
	safe.WriteByte('"')
	for _, r := range text {
		part := string(r)
		switch {
		case r == '\\' || r == '"':
			part = "\\" + part
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029':
			part = fmt.Sprintf(`\u%04x`, r)
		}
		if safe.Len()+len(part) > 2048 {
			safe.WriteString("...[truncated]")
			break
		}
		safe.WriteString(part)
	}
	safe.WriteByte('"')
	return safe.String()
}

func deepWikiResultCategory(raw string) string {
	var result struct {
		IsError bool   `json:"isError"`
		Error   string `json:"error"`
	}
	if len(raw) > mcp.MaxResultJSONBytes || json.Unmarshal([]byte(raw), &result) != nil {
		return "invalid_result"
	}
	switch result.Error {
	case "invalid_call", "call_failed", "invalid_result", "unsupported_content", "remote_tool_error":
		return result.Error
	case "permission denied":
		return "permission_denied"
	case "business execution is locked":
		return "business_locked"
	case "context canceled":
		return "canceled"
	case "context deadline exceeded":
		return "timeout"
	case "":
		if !result.IsError {
			return ""
		}
	}
	return "call_failed"
}

var errInvalidPlan = errors.New("fatal invalid plan; exiting")

func executePlan(ctx context.Context, a *agent.Agent) error {
	a.Tools.SetBusinessAllowed(false)
	if _, _, err := awaitingPlanText(a.Store); err != nil {
		return err
	}
	return a.ExecutePlan(ctx)
}

func awaitingPlanText(store agent.Log) (string, bool, error) {
	w := store.LatestWorkflow()
	if w == nil || w.Phase != session.PhaseAwaitingApproval {
		return "", false, nil
	}
	if w.Plan == nil {
		return "", true, errInvalidPlan
	}
	text, err := store.PlanText(*w.Plan)
	if err != nil {
		// Do not wrap or print the cause: it may contain sensitive plan/history.
		return "", true, errInvalidPlan
	}
	return text, true, nil
}

func displayAwaitingPlan(a *agent.Agent, out io.Writer) error {
	if w := a.LatestWorkflow(); w != nil && w.Phase == session.PhaseAwaitingApproval {
		a.Tools.SetBusinessAllowed(false)
	}
	text, awaiting, err := awaitingPlanText(a.Store)
	if err != nil || !awaiting {
		return err
	}
	// No truncation: tool plans are validated at 32 KiB; assistant_stop plans
	// have no plan-specific cap (model responses are bounded at 4 MiB).
	for _, part := range []string{"Canonical plan (untrusted; controls/backslashes escaped):", terminalPlanText(text), "End canonical plan."} {
		if _, err := fmt.Fprintln(out, part); err != nil {
			return errInvalidPlan
		}
	}
	return nil
}

func terminalPlanText(text string) string {
	var safe strings.Builder
	for _, r := range text {
		switch {
		case r == '\\':
			safe.WriteString(`\\`)
		case r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)):
			if r <= 0xffff {
				fmt.Fprintf(&safe, `\u%04x`, r)
			} else {
				fmt.Fprintf(&safe, `\U%08x`, r)
			}
		default:
			safe.WriteRune(r)
		}
	}
	return safe.String()
}

const workflowHelp = `-mode auto|plan|execute selects the preference for new tasks (default auto), not tool authorization.
auto handles tasks directly or pauses via propose_plan; it does not guarantee a plan before modifications or roll back prior side effects.
plan allows only read/propose_plan and pauses for approval; execute handles new tasks directly with ordinary tool authorization.
/mode views preference and phase; /mode auto|plan|execute and /plan set preference and cancel any awaiting plan, even for the same mode, without a model request.
/execute approves only the current awaiting plan, not the next task or mode preference. /compact does not invalidate or approve a plan.
-prompt pauses and prints a -session recovery path when a plan is submitted. -yes skips ordinary tool approval only; it cannot unlock plan/awaiting_approval.`

func turnStopReason(err error) string {
	switch {
	case errors.Is(err, agent.ErrSessionPersistence):
		return "session persistence failed; exiting"
	case errors.Is(err, errInvalidPlan):
		return errInvalidPlan.Error()
	case errors.Is(err, agent.ErrHook):
		return "turn stopped hook failed"
	default:
		return err.Error()
	}
}

const compactionHelp = `/compact summarizes completed history without tool approval (even without -yes or with -auto-compact=false); summary requests incur additional model API costs.
-auto-compact=true: automatically compact before requests, including -prompt; false disables only automatic compaction.
-compact-trigger 786432: trigger bytes; -compact-target 524288: target bytes.
Budgets count messages JSON plus tools JSON, not tokens or the full HTTP request; require 0 < target < trigger < 1048576.`

// Do not print model error text: summary failures can contain sensitive history
// or summary fragments, including when wrapped in a context-limit error.
func compactionStopReason(err error) string {
	switch {
	case errors.Is(err, agent.ErrSessionPersistence):
		return "session persistence failed; exiting"
	case errors.Is(err, agent.ErrHook):
		return "turn stopped hook failed"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "request deadline exceeded"
	case errors.Is(err, agent.ErrContextLimit):
		return "effective message context exceeds 1 MiB; compact or start a new session"
	default:
		return "summary failed; history and checkpoint unchanged; retry /compact, adjust budgets, or start a new session"
	}
}
