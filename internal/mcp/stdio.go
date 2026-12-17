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
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// maxStdioMessage bounds one newline-delimited JSON-RPC message on stdout.
	maxStdioMessage = 1 << 20
	// maxStdioResponses bounds queued unsolicited/queued responses.
	maxStdioResponses = 64
	// stdioCleanupGrace bounds waiting for a killed process to be reaped.
	stdioCleanupGrace = time.Second
)

// stdioEnvNames are the host variables inherited by stdio MCP children.
// Credentials and other unrelated host state are not propagated; server.Env
// must opt in explicitly to anything else.
var stdioEnvNames = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true,
	"TMPDIR": true, "TMP": true, "TEMP": true,
	"LANG": true, "LC_ALL": true, "LC_CTYPE": true, "LC_MESSAGES": true,
	"LC_NUMERIC": true, "LC_TIME": true, "LC_COLLATE": true, "LC_MONETARY": true,
	"TZ":              true,
	"XDG_CONFIG_HOME": true, "XDG_CACHE_HOME": true, "XDG_DATA_HOME": true,
	"XDG_STATE_HOME": true, "XDG_RUNTIME_DIR": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "ALL_PROXY": true,
	"http_proxy": true, "https_proxy": true, "no_proxy": true, "all_proxy": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "NODE_EXTRA_CA_CERTS": true,
	"SYSTEMROOT": true, "WINDIR": true, "PATHEXT": true,
}

type stdioMessageKind int

const (
	stdioNotification stdioMessageKind = iota
	stdioResponse
)

// stdioConn owns a configured local MCP process and its bounded inbox.
// Process I/O fields are used under the Client operation lock; inbox fields
// are guarded by mu because the reader goroutine writes them concurrently.
type stdioConn struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	dead   bool

	mu            sync.Mutex
	responses     [][]byte
	responseBytes int
	notes         int
	err           error
	wake          chan struct{}
	done          chan struct{}
	once          sync.Once
}

func (s *stdioConn) stopReader() {
	s.once.Do(func() { close(s.done) })
}

func (s *stdioConn) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *stdioConn) fatal(err error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
	if s.cmd != nil && s.cmd.Process != nil {
		killStdioProcess(s.cmd.Process)
	}
	s.signal()
}

func (s *stdioConn) addNotification() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil
	}
	s.notes++
	if s.notes > maxNotifications {
		return errors.New("mcp: more than 64 notifications")
	}
	return nil
}

func (s *stdioConn) addResponse(raw []byte) error {
	s.mu.Lock()
	if s.err != nil {
		s.mu.Unlock()
		return nil
	}
	if len(s.responses) >= maxStdioResponses || s.responseBytes+len(raw) > maxBody {
		s.mu.Unlock()
		return errors.New("mcp: stdio response queue exceeds limit")
	}
	line := append([]byte(nil), raw...)
	s.responses = append(s.responses, line)
	s.responseBytes += len(line)
	s.notes = 0
	s.mu.Unlock()
	s.signal()
	return nil
}

// buildStdioEnv inherits only a small allowlist and overlays configured values.
func buildStdioEnv(configured map[string]string) []string {
	env := map[string]string{}
	for _, entry := range os.Environ() {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "DEEPSEEK_API_KEY" {
			continue
		}
		if stdioEnvNames[name] || strings.HasPrefix(name, "LC_") {
			env[name] = value
		}
	}
	for name, value := range configured {
		env[name] = value
	}
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, name+"="+env[name])
	}
	return out
}

func stdioWithinWorkdir(workdir, dir string) bool {
	root := filepath.Clean(workdir)
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	target := filepath.Clean(dir)
	if real, err := filepath.EvalSymlinks(target); err == nil {
		target = real
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (c *Client) startStdio() error {
	if c.stdio != nil {
		return nil
	}
	if c.server.Type != "stdio" {
		return errors.New("mcp: not a stdio service")
	}
	if c.server.Workdir == "" || !filepath.IsAbs(c.server.Workdir) {
		return errors.New("mcp: stdio requires an absolute workdir")
	}
	dir := c.server.Cwd
	if dir == "" {
		dir = c.server.Workdir
	}
	if !filepath.IsAbs(dir) || !stdioWithinWorkdir(c.server.Workdir, dir) {
		return errors.New("mcp: stdio cwd must stay within workdir")
	}
	cmd := exec.Command(c.server.Command, c.server.Args...)
	cmd.Dir = dir
	cmd.Env = buildStdioEnv(c.server.Env)
	// stderr is diagnostics only; never surface or buffer arbitrary remote text.
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 500 * time.Millisecond
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return errors.New("mcp: stdio stdin unavailable")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return errors.New("mcp: stdio stdout unavailable")
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return errors.New("mcp: stdio process failed to start; not retried")
	}
	conn := &stdioConn{
		cmd:    cmd,
		stdin:  stdin,
		stdout: stdout,
		wake:   make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	c.stdio = conn
	go readStdioLoop(conn)
	return nil
}

func readStdioLoop(conn *stdioConn) {
	br := bufio.NewReaderSize(conn.stdout, 32<<10)
	for {
		line, tooLong, err := readStdioLine(br, maxStdioMessage)
		if tooLong {
			conn.fatal(errors.New("mcp: stdio message exceeds 1 MiB"))
			return
		}
		if err != nil {
			conn.fatal(errors.New("mcp: stdio transport closed; not retried"))
			return
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		kind, err := classifyStdioMessage(line)
		if err != nil {
			conn.fatal(err)
			return
		}
		if kind == stdioNotification {
			if err := conn.addNotification(); err != nil {
				conn.fatal(err)
				return
			}
			continue
		}
		if err := conn.addResponse(line); err != nil {
			conn.fatal(err)
			return
		}
	}
}

// classifyStdioMessage validates the JSON-RPC envelope without needing the
// expected response ID. Notifications are discarded by the reader after
// counting; responses are queued for the matching request.
func classifyStdioMessage(b []byte) (stdioMessageKind, error) {
	if err := strictJSON(b); err != nil {
		return 0, err
	}
	obj, err := object(b)
	if err != nil {
		return 0, err
	}
	for k := range obj {
		switch k {
		case "jsonrpc", "id", "method", "params", "result", "error":
		default:
			return 0, errors.New("mcp: unknown JSON-RPC field")
		}
	}
	var version string
	if json.Unmarshal(obj["jsonrpc"], &version) != nil || version != "2.0" {
		return 0, errors.New("mcp: invalid JSON-RPC version")
	}
	_, hasID := obj["id"]
	method, hasMethod := obj["method"]
	_, hasResult := obj["result"]
	_, hasError := obj["error"]
	params, hasParams := obj["params"]
	if hasMethod {
		var name string
		if json.Unmarshal(method, &name) != nil || name == "" || hasResult || hasError {
			return 0, errors.New("mcp: invalid method message")
		}
		if hasParams {
			trim := bytes.TrimSpace(params)
			if len(trim) == 0 || (trim[0] != '{' && trim[0] != '[') {
				return 0, errors.New("mcp: invalid params")
			}
		}
		if hasID {
			return 0, errors.New("mcp: unsupported server request; no local action performed")
		}
		return stdioNotification, nil
	}
	if !hasID || hasParams || hasResult == hasError {
		return 0, errors.New("mcp: invalid or mismatched JSON-RPC response")
	}
	return stdioResponse, nil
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

func killStdioProcess(p *os.Process) {
	if p == nil {
		return
	}
	_ = syscall.Kill(-p.Pid, syscall.SIGKILL)
	_ = p.Kill()
}

func (c *Client) killStdio(conn *stdioConn) {
	if conn == nil || conn.cmd == nil || conn.cmd.Process == nil {
		return
	}
	killStdioProcess(conn.cmd.Process)
}

// failStdio moves a connection to a terminal failed state and cleans up the
// process; it is always called while the Client operation lock is held.
func (c *Client) failStdio(conn *stdioConn) {
	if conn == nil {
		return
	}
	conn.dead = true
	conn.stopReader()
	c.killStdio(conn)
	if conn.stdin != nil {
		_ = conn.stdin.Close()
	}
	if conn.stdout != nil {
		_ = conn.stdout.Close()
	}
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
			c.failStdio(conn)
		}
		return err
	case <-ctx.Done():
		c.failStdio(conn)
		select {
		case <-done:
		case <-time.After(stdioCleanupGrace):
		}
		return stdioContextError(ctx)
	}
}

func (c *Client) stdioResponse(ctx context.Context, conn *stdioConn, id uint64) (json.RawMessage, error) {
	for {
		conn.mu.Lock()
		if len(conn.responses) > 0 {
			raw := conn.responses[0]
			conn.responses = conn.responses[1:]
			conn.responseBytes -= len(raw)
			conn.mu.Unlock()
			result, note, err := parseMessage(raw, id)
			if err != nil {
				c.failStdio(conn)
				return nil, err
			}
			if note {
				continue
			}
			return result, nil
		}
		if conn.err != nil {
			err := conn.err
			conn.mu.Unlock()
			c.failStdio(conn)
			return nil, err
		}
		conn.mu.Unlock()
		select {
		case <-ctx.Done():
			c.failStdio(conn)
			return nil, stdioContextError(ctx)
		case <-conn.wake:
		case <-conn.done:
			c.failStdio(conn)
			return nil, errors.New("mcp: stdio transport closed; not retried")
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

// closeStdioState is the cleanup path used by Close after marking the client
// cleanupDone. It bounds every wait so shutdown cannot hang indefinitely.
func (c *Client) closeStdioState(ctx context.Context) error {
	conn := c.stdio
	c.stdio = nil
	if conn == nil {
		return nil
	}
	conn.dead = true
	conn.stopReader()
	_ = conn.stdin.Close()
	done := make(chan struct{})
	go func() {
		_ = conn.cmd.Wait()
		close(done)
	}()
	var err error
	select {
	case <-done:
		c.killStdio(conn)
	case <-ctx.Done():
		c.killStdio(conn)
		select {
		case <-done:
		case <-time.After(stdioCleanupGrace):
		}
		err = stdioContextError(ctx)
	}
	if conn.stdout != nil {
		_ = conn.stdout.Close()
	}
	return err
}

// closeStdio is kept as the transport-facing close entry point. Older callers
// use this name via client.go.
func (c *Client) closeStdio(ctx context.Context) error {
	return c.closeStdioState(ctx)
}
