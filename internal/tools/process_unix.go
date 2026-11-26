//go:build darwin || linux

package tools

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

type ProcessResult struct {
	Output    string `json:"output"`
	ExitCode  int    `json:"exit_code"`
	TimedOut  bool   `json:"timed_out"`
	Canceled  bool   `json:"canceled"`
	Truncated bool   `json:"truncated"`
}
type limitedOutput struct {
	mu        sync.Mutex
	b         []byte
	truncated bool
}

func (w *limitedOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	keep := MaxOutput - len(w.b)
	if len(p) > keep {
		w.truncated = true
		p = p[:keep]
	}
	w.b = append(w.b, p...)
	return n, nil
}
func (r *Registry) bash(ctx context.Context, a args) (any, error) {
	timeout := r.BashTimeout
	if a.Timeout != nil {
		timeout = time.Duration(*a.Timeout) * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "bash", "-lc", *a.Command)
	cmd.Dir = r.Workdir
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "DEEPSEEK_API_KEY=") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Kill the whole group, not just the shell. WaitDelay also bounds pipe waits.
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 500 * time.Millisecond
	output := &limitedOutput{}
	cmd.Stdout = output
	cmd.Stderr = output
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	err := cmd.Wait()
	// Clean up background descendants even if their parent shell already exited.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	result := ProcessResult{Output: strings.ToValidUTF8(string(output.b), "�"), ExitCode: cmd.ProcessState.ExitCode(), Truncated: output.truncated}
	if len(result.Output) > MaxOutput {
		result.Output = result.Output[:MaxOutput]
		for !utf8.ValidString(result.Output) {
			result.Output = result.Output[:len(result.Output)-1]
		}
		result.Truncated = true
	}
	if runCtx.Err() != nil {
		result.TimedOut = ctx.Err() == nil
		result.Canceled = ctx.Err() != nil
	}
	if err != nil && result.ExitCode == 0 {
		result.ExitCode = -1
	}
	return result, nil
}
