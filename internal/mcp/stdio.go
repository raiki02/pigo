package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// maxStdioMessage bounds one newline-delimited JSON-RPC message on stdout.
const maxStdioMessage = 1 << 20

type stdioMessage struct {
	raw []byte
	err error
}

// stdioConn owns a configured local MCP process. All fields except the
// channels are used only while the Client operation lock is held.
type stdioConn struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	msgs   chan stdioMessage
	done   chan struct{}
	once   sync.Once
	dead   bool
}

func (s *stdioConn) stopReader() {
	s.once.Do(func() { close(s.done) })
}

func (c *Client) startStdio() error {
	if c.stdio != nil {
		return nil
	}
	if c.server.Type != "stdio" {
		return errors.New("mcp: not a stdio service")
	}
	cmd := exec.Command(c.server.Command, c.server.Args...)
	cmd.Dir = c.server.Workdir
	env := map[string]string{}
	for _, entry := range os.Environ() {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "DEEPSEEK_API_KEY" {
			continue
		}
		env[name] = value
	}
	for name, value := range c.server.Env {
		env[name] = value
	}
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	cmd.Env = make([]string, 0, len(names))
	for _, name := range names {
		cmd.Env = append(cmd.Env, name+"="+env[name])
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return errors.New("mcp: stdio stdin unavailable")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return errors.New("mcp: stdio stdout unavailable")
	}
	// stderr is diagnostics only; never surface or buffer arbitrary remote text.
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 500 * time.Millisecond
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return errors.New("mcp: stdio process failed to start; not retried")
	}
	conn := &stdioConn{
		cmd:    cmd,
		stdin:  stdin,
		stdout: stdout,
		msgs:   make(chan stdioMessage, 4),
		done:   make(chan struct{}),
	}
	c.stdio = conn
	go readStdioLoop(conn)
	return nil
}

func readStdioLoop(conn *stdioConn) {
	defer close(conn.msgs)
	br := bufio.NewReaderSize(conn.stdout, 32<<10)
	for {
		line, tooLong, err := readStdioLine(br, maxStdioMessage)
		if tooLong {
			sendStdioMessage(conn, stdioMessage{err: errors.New("mcp: stdio message exceeds 1 MiB")})
			return
		}
		if err != nil {
			sendStdioMessage(conn, stdioMessage{err: errors.New("mcp: stdio transport closed; not retried")})
			return
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if !sendStdioMessage(conn, stdioMessage{raw: line}) {
			return
		}
	}
}

func sendStdioMessage(conn *stdioConn, msg stdioMessage) bool {
	select {
	case conn.msgs <- msg:
		return true
	case <-conn.done:
		return false
	}
}

func readStdioLine(br *bufio.Reader, limit int) ([]byte, bool, error) {
	var line []byte
	for {
		part, err := br.ReadSlice('\n')
		if len(line)+len(part) > limit {
			return nil, true, nil
		}
		line = append(line, part...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		line = bytes.TrimSuffix(line, []byte("\n"))
		line = bytes.TrimSuffix(line, []byte("\r"))
		return line, false, nil
	}
}

func (c *Client) killStdio(conn *stdioConn) {
	if conn == nil || conn.cmd == nil || conn.cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-conn.cmd.Process.Pid, syscall.SIGKILL)
}

func stdioContextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("mcp: request timed out: %w", err)
		}
		return fmt.Errorf("mcp: request canceled or timed out: %w", err)
	}
	return errors.New("mcp: stdio request failed")
}

func (c *Client) stdioSend(ctx context.Context, conn *stdioConn, body []byte) error {
	if conn == nil || conn.dead {
		return errors.New("mcp: stdio transport unavailable; not retried")
	}
	if len(body)+1 > maxStdioMessage {
		return errors.New("mcp: stdio request exceeds 1 MiB")
	}
	line := make([]byte, len(body)+1)
	copy(line, body)
	line[len(body)] = '\n'
	done := make(chan error, 1)
	go func() {
		n, err := conn.stdin.Write(line)
		if err == nil && n != len(line) {
			err = io.ErrShortWrite
		}
		if err != nil {
			done <- errors.New("mcp: stdio write failed; not retried")
			return
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			conn.dead = true
			c.killStdio(conn)
			conn.stopReader()
			_ = conn.stdin.Close()
		}
		return err
	case <-ctx.Done():
		conn.dead = true
		c.killStdio(conn)
		conn.stopReader()
		// Closing our end also unblocks a writer whose reader escaped the group.
		_ = conn.stdin.Close()
		<-done
		return stdioContextError(ctx)
	}
}

func (c *Client) stdioResponse(ctx context.Context, conn *stdioConn, id uint64) (json.RawMessage, error) {
	total, notes := 0, 0
	for {
		select {
		case <-ctx.Done():
			conn.dead = true
			c.killStdio(conn)
			conn.stopReader()
			return nil, stdioContextError(ctx)
		case msg, ok := <-conn.msgs:
			if !ok {
				return nil, errors.New("mcp: stdio transport closed; not retried")
			}
			if msg.err != nil {
				conn.dead = true
				c.killStdio(conn)
				conn.stopReader()
				return nil, msg.err
			}
			total += len(msg.raw)
			if total > maxBody {
				conn.dead = true
				c.killStdio(conn)
				conn.stopReader()
				return nil, errors.New("mcp: stdio messages exceed 4 MiB")
			}
			result, note, err := parseMessage(msg.raw, id)
			if err != nil {
				return nil, err
			}
			if note {
				notes++
				if notes > maxNotifications {
					return nil, errors.New("mcp: more than 64 notifications")
				}
				continue
			}
			return result, nil
		}
	}
}

func (c *Client) postStdio(ctx context.Context, body []byte, id uint64) (json.RawMessage, error) {
	if c.stdio == nil {
		if err := c.startStdio(); err != nil {
			return nil, err
		}
	}
	conn := c.stdio
	if err := c.stdioSend(ctx, conn, body); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, nil
	}
	return c.stdioResponse(ctx, conn, id)
}

func (c *Client) closeStdio(ctx context.Context) error {
	conn := c.stdio
	c.stdio = nil
	if conn == nil {
		return nil
	}
	conn.dead = true
	conn.stopReader()
	_ = conn.stdin.Close()
	// Close stdin for a graceful exit, but never wait past the cleanup budget.
	done := make(chan struct{})
	go func() {
		_ = conn.cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
		c.killStdio(conn)
		_ = conn.stdout.Close()
		return nil
	case <-ctx.Done():
		c.killStdio(conn)
		<-done
		_ = conn.stdout.Close()
		return stdioContextError(ctx)
	}
}
