package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"pigo/internal/agent"
	"pigo/internal/config"
	"pigo/internal/deepseek"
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
	c, err := config.Parse(args, getenv)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(out, "Pigo: -workdir DIR -prompt TEXT -session FILE -model NAME -base-url URL -yes -max-steps N -request-timeout 120s -bash-timeout 60s")
		fmt.Fprintln(out, compactionHelp)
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
	input := newInput(root, in)
	auth := func(ctx context.Context, call deepseek.ToolCall) bool {
		if c.Yes {
			return true
		}
		if c.Prompt != "" {
			return false
		}
		fmt.Fprintf(errout, "\nAllow %s %s? [y/N] ", call.Function.Name, call.Function.Arguments)
		answer, err := input.next(ctx)
		return err == nil && (strings.EqualFold(strings.TrimSpace(answer), "y") || strings.EqualFold(strings.TrimSpace(answer), "yes"))
	}
	registry, err := tools.New(c.Workdir, c.BashTimeout, auth)
	if err == nil {
		err = registry.ProtectSession(store.Path)
	}
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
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
	a, err := agent.New(client, registry, store, c.MaxSteps, agent.CompactionOptions{
		Auto: c.AutoCompact, TriggerBytes: c.CompactTrigger, TargetBytes: c.CompactTarget,
	})
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	a.Text = func(s string) { fmt.Fprint(out, s) }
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
		if result == "" {
			fmt.Fprintf(errout, "\n[tool %s]\n", call.Function.Name)
		} else if strings.Contains(result, `"error"`) {
			fmt.Fprintf(errout, "[tool %s result] %s\n", call.Function.Name, result)
		}
	}
	turn := func(prompt string) error {
		ctx, end := state.begin(root)
		defer end()
		compactionStarted, compactionFailed = false, false
		err := a.RunTurn(ctx, prompt)
		fmt.Fprintln(out)
		if err != nil {
			if compactionFailed {
				// A wrapped summary/model error may contain historical data.
				fmt.Fprintln(errout, "Turn stopped:", compactionStopReason(err))
			} else {
				fmt.Fprintln(errout, "Turn stopped:", err)
			}
		}
		return err
	}
	if c.Prompt != "" {
		if err := turn(c.Prompt); err != nil {
			return 1
		}
		return 0
	}
	fmt.Fprintln(errout, "Pigo interactive: /help, /compact, /exit. Ctrl+C cancels an active turn or compaction; at idle it exits.")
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
		switch strings.TrimSpace(line) {
		case "/exit":
			return 0
		case "/help":
			fmt.Fprintln(out, "Enter a coding task. /exit quits; /help shows help. write/edit/bash require approval unless -yes. Bash is not a sandbox.")
			fmt.Fprintln(out, compactionHelp)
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
		case "":
			continue
		}
		if err := turn(line); err != nil {
			// Disk errors poison this store; never continue to perform side effects.
			if errors.Is(err, agent.ErrSessionPersistence) {
				return 1
			}
		}
		if root.Err() != nil {
			return 0
		}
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
