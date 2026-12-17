package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"pigo/internal/agent"
	"pigo/internal/config"
	"pigo/internal/deepseek"
	"pigo/internal/eventlog"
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
	return runWithMCPFactory(args, in, out, errout, getenv, signals, func(server config.MCPServer) MCPLifecycle {
		return mcp.New(server)
	})
}

// Injection is package-private; disabled services never construct a client.
type MCPLifecycle interface {
	tools.RemoteClient
	Initialize(context.Context) error
	Close(context.Context) error
}

func runWithMCPFactory(args []string, in io.Reader, out, errout io.Writer, getenv func(string) string, signals <-chan os.Signal, factory func(config.MCPServer) MCPLifecycle) int {
	c, err := config.Parse(args, getenv)
	if errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprintln(out, "Pigo: -workdir DIR -prompt TEXT -session FILE -mode auto|plan|execute -model NAME "+
			"-thinking enabled|disabled -show-thinking=true -base-url URL -yes -max-steps N "+
			"-max-subagents 4 -subagent-max-steps 10 -request-timeout 120s -bash-timeout 60s -log-file FILE")
		fmt.Fprintln(out, "-thinking defaults to DEEPSEEK_THINKING or enabled; -show-thinking=false hides stderr reasoning only, not persistence or API forwarding. Summary requests use thinking disabled.")
		fmt.Fprintln(out, permissionHelp)
		fmt.Fprintln(out, workflowHelp)
		_, _ = fmt.Fprintln(out, subagentHelp)
		fmt.Fprintln(out, compactionHelp)
		fmt.Fprintln(out, navigationHelp)
		fmt.Fprintln(out, mcpHelp)
		return 0
	}
	if err != nil {
		fmt.Fprintln(errout, err)
		return 2
	}
	var diag *eventlog.Logger
	var diagPath string
	trace := func(component string) agent.TraceFunc {
		return func(level, event string, fields map[string]any) {
			if diag == nil {
				return
			}
			merged := make(map[string]any, len(fields)+1)
			for k, v := range fields {
				merged[k] = v
			}
			if _, ok := merged["component"]; !ok {
				merged["component"] = component
			}
			diag.Log(level, event, merged)
		}
	}
	logEvent := trace("main")
	store, err := session.Open(c.Session, c.Workdir, c.Model)
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	defer func() { store.Close() }()
	syncDiag := func(sessionPath string) {
		path := c.LogPath(sessionPath)
		if path == diagPath && (diag != nil || path == "") {
			return
		}
		if diag != nil {
			_ = diag.Close()
			diag, diagPath = nil, ""
		}
		if path == "" {
			return
		}
		l, logErr := eventlog.Open(path, eventlog.DefaultMaxBytes, c.APIKey)
		if logErr != nil {
			fmt.Fprintln(errout, "Log disabled:", boundedTerminalString(logErr.Error()))
			return
		}
		diag, diagPath = l, path
	}
	defer func() {
		if diag != nil {
			_ = diag.Close()
		}
	}()
	syncDiag(store.Path)
	for _, w := range store.Warnings {
		fmt.Fprintln(errout, w)
	}
	fmt.Fprintln(errout, "Session:", store.Path)
	logEvent("info", "startup", map[string]any{
		"workdir": c.Workdir, "model": store.Metadata.Model, "base_url": urlHostOnly(c.BaseURL),
		"mode": c.Mode, "thinking": c.Thinking, "permission_mode": c.Permissions.Mode,
		"max_steps": c.MaxSteps, "max_subagents": c.MaxSubagents, "subagent_max_steps": c.SubagentMaxSteps,
		"request_timeout_ms": c.RequestTimeout.Milliseconds(), "bash_timeout_ms": c.BashTimeout.Milliseconds(),
		"auto_compact": c.AutoCompact, "compact_trigger_bytes": c.CompactTrigger, "compact_target_bytes": c.CompactTarget,
		"mcp_servers": len(c.MCPServers), "permission_rules": len(c.Permissions.Rules),
		"session_path": store.Path, "log_path": c.LogPath(store.Path),
	})
	logEvent("info", "session.open", map[string]any{"path": store.Path, "warnings": len(store.Warnings)})
	for _, w := range store.Warnings {
		logEvent("warn", "session.warning", map[string]any{"text": w})
	}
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
	defer func() {
		if registry != nil {
			registry.SetBusinessAllowed(false)
		}
	}()
	var remotes []tools.RemoteClient
	var lifecycles []MCPLifecycle
	defer func() {
		for i := len(lifecycles) - 1; i >= 0; i-- {
			closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			err := lifecycles[i].Close(closeCtx)
			cancel()
			if err != nil {
				category := mcpFailureCategory(err, "cleanup_failed")
				fmt.Fprintln(errout, "MCP cleanup warning:", category)
				logEvent("warn", "mcp.cleanup_warning", map[string]any{"category": category})
			}
		}
	}()
	for _, server := range c.MCPServers {
		if server.Disabled {
			continue
		}
		if server.Type == "stdio" && !c.AllowMCPStdio {
			fmt.Fprintf(errout, "MCP %s: skipped configured stdio service; pass -allow-mcp-stdio to permit starting its local command (skipped in all modes, including plan).\n", server.ID)
			logEvent("warn", "mcp.stdio_skipped", map[string]any{"server": server.ID, "category": "stdio_not_allowed"})
			continue
		}
		if server.Type == "stdio" {
			fmt.Fprintf(errout, "MCP %s: starting configured local stdio process (explicitly enabled by -allow-mcp-stdio) for metadata discovery; it runs with workdir %s, inherits only a minimal environment plus configured env, and receives no project source or task question over MCP. Plan mode can call tools classified as read.\n", server.ID, c.Workdir)
		} else {
			fmt.Fprintf(errout, "MCP %s: initializing metadata with configured headers; no project source, task question or workdir sent. Plan mode can call tools classified as read.\n", server.ID)
		}
		remote := factory(server)
		if remote == nil || reflect.ValueOf(remote).Kind() == reflect.Ptr && reflect.ValueOf(remote).IsNil() {
			fmt.Fprintln(errout, "MCP initialization stopped: initialization_failed")
			logEvent("error", "mcp.init_failed", map[string]any{"server": server.ID, "category": "initialization_failed"})
			return 1
		}
		// Register cleanup before Initialize: failed discovery may own a session.
		// A canceled root must not prevent bounded, non-replaying DELETE cleanup.
		lifecycles = append(lifecycles, remote)
		initCtx, cancel := context.WithTimeout(root, server.Timeout)
		err := remote.Initialize(initCtx)
		cancel()
		if err == nil {
			err = root.Err()
		}
		if err != nil {
			category := mcpFailureCategory(err, "initialization_failed")
			fmt.Fprintln(errout, "MCP initialization stopped:", category)
			logEvent("error", "mcp.init_failed", map[string]any{"server": server.ID, "category": category})
			return 1
		}
		remotes = append(remotes, remote)
	}
	compactionStarted, compactionFailed := false, false
	// Hold this through the entire confirmation so child events cannot overwrite
	// a prompt or consume another worker's answer. No model/tool I/O holds it.
	var displayMu sync.Mutex
	grants := make(fileGrants)
	build := func(store *session.Store, mode session.Mode) (*agent.Agent, error) {
		registry, err := tools.New(c.Workdir, c.BashTimeout, nil)
		if err != nil {
			return nil, err
		}
		confirm := func(ctx context.Context, req tools.PermissionRequest) bool {
			logEvent("info", "permission.request", map[string]any{
				"tool": req.Call.Function.Name, "target": req.Target, "reason": req.Reason, "can_remember": req.CanRemember,
			})
			allowed := false
			if c.Prompt == "" {
				displayMu.Lock()
				allowed = grants.confirm(ctx, input, errout, registry, req)
				displayMu.Unlock()
			}
			logEvent("info", "permission.result", map[string]any{
				"tool": req.Call.Function.Name, "target": req.Target, "allowed": allowed,
			})
			return allowed
		}
		if err := registry.ConfigurePermissions(c.Permissions, confirm); err != nil {
			return nil, err
		}
		if err := registry.SetRemote(remotes...); err != nil {
			return nil, errors.New("MCP initialization stopped: invalid_metadata")
		}
		if diag != nil && c.LogFile != "" {
			if err := registry.ProtectFile(c.LogFile); err != nil {
				return nil, errors.New("log file protection failed")
			}
		}
		client, err := deepseek.NewClient(c.BaseURL, c.APIKey, store.Metadata.Model, c.RequestTimeout)
		if err != nil {
			return nil, err
		}
		// Recovery also validates plans. Classify invalid awaiting references before
		// construction so arbitrary PlanText errors never reach terminal output.
		registry.SetBusinessAllowed(false)
		if _, _, err := awaitingPlanText(store); err != nil {
			return nil, err
		}
		a, err := agent.NewWithMode(client, registry, store, c.MaxSteps, mode, agent.CompactionOptions{
			Auto: c.AutoCompact, TriggerBytes: c.CompactTrigger, TargetBytes: c.CompactTarget,
		})
		if err != nil {
			return nil, err
		}
		a.Thinking = c.Thinking
		a.Trace = trace("main")
		a.Subagents = &agent.Dispatcher{
			Model: client, Parent: registry, MaxSteps: c.SubagentMaxSteps,
			MaxParallel: c.MaxSubagents, Thinking: c.Thinking,
			Trace: trace("dispatcher"),
			Event: func(event agent.SubagentEvent) {
				displayMu.Lock()
				defer displayMu.Unlock()
				_, _ = fmt.Fprintf(errout, "[subagent %s] %s (%s)\n", event.State, boundedTerminalString(event.Name), event.Role)
			},
		}
		if err := registry.SetDispatch(a.Subagents); err != nil {
			return nil, err
		}
		a.Text = func(s string) { fmt.Fprint(out, terminalPlanText(s)) }
		if c.ShowThinking && c.Thinking == "enabled" {
			a.Reasoning, a.ReasoningEnd = thinkingCallbacks(errout)
		}
		a.CompactionEvent = func(event agent.CompactionEvent) {
			if event.State == "circuit_open" {
				fmt.Fprintln(errout, "[compact circuit_open] automatic summaries paused after 3 failures; use /compact to recover")
				return
			}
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
			if call.Function.Name == "dispatch_subagents" {
				if result == "" {
					_, _ = fmt.Fprintln(errout, "\n[tool dispatch_subagents] child model requests incur additional API costs")
				} else {
					var failure struct {
						Error string `json:"error"`
					}
					if json.Unmarshal([]byte(result), &failure) != nil || failure.Error != "" {
						fmt.Fprintln(errout, "[tool dispatch_subagents result] delegation_failed")
					}
				}
				return
			}
			if _, remote := registry.RemoteTool(call.Function.Name); remote {
				if result == "" {
					fmt.Fprintf(errout, "\n[tool %s]\n", call.Function.Name)
				} else if category := mcpResultCategory(result); category != "" {
					fmt.Fprintf(errout, "[tool %s result] %s\n", call.Function.Name, category)
				}
				return
			}
			if result == "" {
				fmt.Fprintf(errout, "\n[tool %s]\n", call.Function.Name)
			} else if o := tools.Inspect(result); o.Failed() {
				fmt.Fprintf(errout, "[tool %s failed] error=%s status=%s exit=%d timeout=%t\n", call.Function.Name, boundedTerminalString(o.Error), boundedTerminalString(o.Status), o.ExitCode, o.TimedOut)
			}
		}
		return a, nil
	}
	a, err := build(store, session.Mode(c.Mode))
	if err != nil {
		fmt.Fprintln(errout, turnStopReason(err))
		return 1
	}
	registry = a.Tools
	// A candidate owns its Store until construction succeeds and the old Store
	// closes. A close failure is fatal: resource ownership is no longer certain.
	switchSession := func(candidate *session.Store) (fatal bool, err error) {
		next, err := build(candidate, a.Mode())
		if err != nil {
			candidate.Close()
			return false, err
		}
		if err := store.Close(); err != nil {
			next.Tools.SetBusinessAllowed(false)
			candidate.Close()
			return true, err
		}
		registry.SetBusinessAllowed(false)
		clear(grants)
		store, a, registry = candidate, next, next.Tools
		syncDiag(store.Path)
		for _, warning := range store.Warnings {
			fmt.Fprintln(errout, warning)
		}
		fmt.Fprintln(errout, "Session:", boundedTerminalString(store.Path))
		logEvent("info", "session.switch", map[string]any{"path": store.Path, "warnings": len(store.Warnings)})
		return false, nil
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
			if errors.Is(err, agent.ErrHook) || errors.Is(err, agent.ErrSessionPersistence) || errors.Is(err, errInvalidPlan) || errors.Is(err, deepseek.ErrMissingReasoning) {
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
	fmt.Fprintln(errout, "Pigo interactive: /help, /permissions, /new, /list, /resume, /mode, /plan, /execute, /compact, /exit. Ctrl+C cancels an active turn or compaction; at idle it exits.")
	fmt.Fprintln(errout, workflowHelp)
	fmt.Fprintf(errout, "Permission mode: %s; %d configured rules.\n", c.Permissions.Mode, len(c.Permissions.Rules))
	fmt.Fprintln(errout, compactionHelp)
	fmt.Fprintln(errout, navigationHelp)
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
		case "/permissions":
			if len(fields) == 2 && fields[1] == "reset" {
				clear(grants)
			} else if len(fields) != 1 {
				fmt.Fprintln(errout, "Usage: /permissions [reset]")
				continue
			}
			fmt.Fprintf(out, "permission-mode=%s rules=%d temporary-file-grants=%d\n", c.Permissions.Mode, len(c.Permissions.Rules), len(grants))
			continue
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
		case "/resume":
			if !(len(fields) == 2 && fields[1] != "--session" || len(fields) == 3 && fields[1] == "--session") {
				fmt.Fprintln(errout, "Usage: /resume ID | /resume --session ID")
				continue
			}
		case "/execute", "/help", "/compact", "/exit", "/new", "/list":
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
		case "/list":
			summaries, err := session.List(c.Workdir)
			if err != nil {
				fmt.Fprintln(errout, "List stopped:", boundedTerminalString(err.Error()))
				continue
			}
			if len(summaries) == 0 {
				fmt.Fprintln(out, "No sessions.")
			}
			for _, summary := range summaries {
				marker := " "
				if sameSessionFile(summary.Path, store.Path) {
					marker = "*"
				}
				if summary.Err != nil {
					fmt.Fprintf(out, "%s %s [unreadable: %s]\n", marker, boundedTerminalString(summary.ID), boundedTerminalString(summary.Err.Error()))
					continue
				}
				preview := "(no user messages)"
				if summary.HasUser {
					preview = summary.FirstUser
				}
				fmt.Fprintf(out, "%s %s %s\n", marker, boundedTerminalString(summary.ID), boundedTerminalString(preview))
			}
			continue
		case "/new", "/resume":
			var candidate *session.Store
			var err error
			if fields[0] == "/new" {
				candidate, err = session.Open("", c.Workdir, c.Model)
			} else {
				var path string
				path, err = session.ResolveSession(c.Workdir, fields[len(fields)-1])
				if err == nil && sameSessionFile(path, store.Path) {
					fmt.Fprintln(out, "Already in session:", boundedTerminalString(path))
					continue
				}
				if err == nil {
					candidate, err = session.OpenExisting(path, c.Workdir)
				}
			}
			fatal := false
			if err == nil {
				fatal, err = switchSession(candidate)
			}
			if err != nil {
				fmt.Fprintln(errout, "Session switch stopped:", boundedTerminalString(turnStopReason(err)))
				if fatal {
					return 1
				}
				continue
			}
			if err := pauseNotice(); err != nil {
				fmt.Fprintln(errout, turnStopReason(err))
				return 1
			}
			continue
		case "/exit":
			return 0
		case "/help":
			fmt.Fprintln(out, "Enter a coding task. /exit quits; /help shows help. Bash is not a sandbox.")
			fmt.Fprintln(out, permissionHelp)
			fmt.Fprintln(out, workflowHelp)
			_, _ = fmt.Fprintln(out, subagentHelp)
			fmt.Fprintln(out, compactionHelp)
			fmt.Fprintln(out, mcpHelp)
			fmt.Fprintln(out, navigationHelp)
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

func sameSessionFile(left, right string) bool {
	l, err := os.Stat(left)
	if err != nil {
		return false
	}
	r, err := os.Stat(right)
	return err == nil && os.SameFile(l, r)
}

// urlHostOnly keeps startup diagnostics free of any path, query or userinfo.
func urlHostOnly(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

const navigationHelp = `/new starts an independent session; /list lists default sessions with first user previews (* marks current).
/resume ID or /resume --session ID resumes an existing default session; optional .jsonl suffix, no paths or list indexes.
Navigation makes no model requests and preserves awaiting plans. Sessions live in <real workdir>/.pigo/sessions/.
-session FILE retains startup path behavior, including external files; /list and interactive resume use only the default directory.`

const mcpHelp = `MCP: reads <real workdir>/mcp.json by default; absent file means no MCP client or network.
-mcp-config PATH loads a single file; relative paths use startup CWD, with no search or merge.
Configured HTTP services send static headers during startup metadata discovery (also in plan mode).
Configured stdio services are skipped unless -allow-mcp-stdio is explicitly passed (in every mode, including plan); -yes does not enable it.
When allowed, stdio commands start as local processes in real workdir or configured relative cwd inside it; not sandboxed, stderr is discarded, only a minimal environment plus configured env is inherited (DEEPSEEK_API_KEY only when explicitly configured).
Metadata discovery sends no project source or task question over MCP; plan mode can call tools classified as read.
Timeout defaults to 60s, >0 and <=300s; each service cleanup is bounded to 3s.
MCP calls (including planning reads) use the permission policy. Confirmation shows service, origin, remote tool and bounded arguments.
-yes skips ordinary authorization only, never plan/await locks or plan approval. Remote results/history are persisted in the session and sent to DeepSeek (including summaries).
Connection settings come only from current configuration, not restored history; /new and /resume reuse connections.
Supports MCP 2025-06-18 Streamable HTTP POST JSON/SSE and stdio newline-delimited JSON-RPC, not legacy SSE, OAuth or background GET.
Local argument validation checks bounded JSON objects; full schema semantics are checked remotely.
Cancellation may leave remote execution uncertain; calls are never replayed or retried.`

func mcpFailureCategory(err error, fallback string) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return fallback
	}
}

func mcpArgumentsDisplay(raw string) string {
	var fields map[string]json.RawMessage
	if len(raw) > 32<<10 || config.StrictJSON([]byte(raw)) != nil || json.Unmarshal([]byte(raw), &fields) != nil || fields == nil {
		return "invalid_arguments"
	}
	return boundedTerminalString(raw)
}

// Bound escaped output, not input bytes; escape LF too to prevent prompt spoofing.
func boundedTerminalString(text string) string {
	preview, _ := terminalPreview(text)
	return preview
}

func terminalPreview(text string) (string, bool) {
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
			safe.WriteString(`...[truncated]"`)
			return safe.String(), true
		}
		safe.WriteString(part)
	}
	safe.WriteByte('"')
	return safe.String(), false
}

func mcpResultCategory(raw string) string {
	var result struct {
		tools.Outcome
		Code string `json:"code"`
	}
	if len(raw) > mcp.MaxResultJSONBytes || json.Unmarshal([]byte(raw), &result) != nil {
		return "invalid_result"
	}
	// Local preflight and circuit failures never reached the remote service.
	switch result.Code {
	case "denied":
		return "permission_denied"
	case "invalid_call", "batch_rejected", "circuit_open":
		return result.Code
	}
	if result.Status == "denied" {
		return "permission_denied"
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

// Agent owns request boundaries; these synchronous callbacks only format blocks.
func thinkingCallbacks(out io.Writer) (func(string), func()) {
	active := false
	return func(s string) {
			if s == "" {
				return
			}
			if !active {
				fmt.Fprintln(out, "[thinking]")
				active = true
			}
			fmt.Fprint(out, terminalPlanText(s))
		}, func() {
			if active {
				fmt.Fprintln(out, "\n[/thinking]")
				active = false
			}
		}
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

const subagentHelp = `Subagents: the main agent may dispatch independent tasks concurrently and waits for all reports before continuing.
-max-subagents 4 (1..8) limits each batch; -subagent-max-steps 10 (1..50) limits requests per child.
Children have independent memory history and role-specific tools (explore/research: read/ls/glob/grep; verify adds bash); no recursive delegation, plan approval or child compaction.
Child model requests incur extra API costs. Delegation does not authorize writes/bash/MCP; -yes skips ordinary confirmation only.
Child intermediate history is not saved, but prompts and final reports remain in the main session. Cancellation does not undo side effects.
Status goes to stderr, not stdout; children share the workspace and MCP sessions, not an OS sandbox.`

const workflowHelp = `-mode auto|plan|execute selects the preference for new tasks (default auto), not tool authorization.
auto handles tasks directly or pauses via propose_plan; it does not guarantee a plan before modifications or roll back prior side effects.
plan permits reads, stages edits, denies execution and pauses for approval; execute handles new tasks directly with ordinary tool authorization.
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
	case errors.Is(err, deepseek.ErrMissingReasoning):
		return "historical assistant reasoning is missing; start a new session or use -thinking disabled"
	default:
		return err.Error()
	}
}

const compactionHelp = `/compact summarizes completed history without tool approval (even without -yes or with -auto-compact=false); summary requests incur additional model API costs.
-auto-compact=true: automatically compact before requests, including -prompt; false disables micro and automatic/reactive summaries, not the 192 KiB tool text budget.
-compact-trigger 786432: trigger bytes; -compact-target 524288: target bytes.
Normal model requests retry transient HTTP errors up to twice within -max-steps. Context rejection allows one smaller retry per turn.
Three automatic summary failures pause automatic summaries until successful /compact or session reload.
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
