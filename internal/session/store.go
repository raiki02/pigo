package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"pigo/internal/deepseek"
)

const Version = 1

// Compaction covers the first ThroughMessage original messages. The count is
// also the starting index of the retained suffix; it is not a message ID.
type Compaction struct {
	Version        int    `json:"version"`
	ThroughMessage int    `json:"through_message"`
	Summary        string `json:"summary"`
}

type Metadata struct {
	Version int    `json:"version"`
	Workdir string `json:"workdir"`
	Model   string `json:"model"`
}
type record struct {
	Type       string            `json:"type"`
	Metadata   *Metadata         `json:"metadata,omitempty"`
	Message    *deepseek.Message `json:"message,omitempty"`
	Compaction *Compaction       `json:"compaction,omitempty"`
}

func (r *record) UnmarshalJSON(b []byte) error {
	// Check field presence, not just non-nil pointers: mixed records with an
	// explicit null payload are invalid too.
	type plain record
	var decoded plain
	if err := decode(b, &decoded); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return err
	}
	for _, field := range []string{"metadata", "message", "compaction"} {
		_, present := fields[field]
		if present != (decoded.Type == field) {
			return errors.New("invalid or mixed session record fields")
		}
	}
	switch decoded.Type {
	case "metadata":
		if decoded.Metadata == nil {
			return errors.New("missing metadata")
		}
	case "message":
		if decoded.Message == nil {
			return errors.New("missing message")
		}
	case "compaction":
		if decoded.Compaction == nil {
			return errors.New("missing compaction")
		}
	default:
		return errors.New("unknown session record type")
	}
	*r = record(decoded)
	return nil
}

type Store struct {
	file       *os.File
	Path       string
	Metadata   Metadata
	Warnings   []string
	messages   []deepseek.Message
	compaction *Compaction
	failed     bool
}

func Open(path, workdir, model string) (*Store, error) {
	root, err := filepath.Abs(workdir)
	if err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	if st, e := os.Stat(root); e != nil || !st.IsDir() {
		return nil, errors.New("invalid workdir")
	}
	if path == "" {
		dir := root
		for _, part := range []string{".pigo", "sessions"} {
			dir = filepath.Join(dir, part)
			if st, e := os.Lstat(dir); e == nil && (st.Mode()&os.ModeSymlink != 0 || !st.IsDir()) {
				return nil, errors.New("session directory must not be a symlink or non-directory")
			}
			if err = os.MkdirAll(dir, 0700); err != nil {
				return nil, err
			}
			if err = os.Chmod(dir, 0700); err != nil {
				return nil, err
			}
		}
		tmp, e := os.CreateTemp(dir, time.Now().UTC().Format("20060102T150405")+"-*.jsonl")
		if e != nil {
			return nil, e
		}
		path = tmp.Name()
		if err = tmp.Close(); err != nil {
			return nil, err
		}
	} else {
		path, err = filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, err
		}
	}
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	ok := false
	defer func() {
		if !ok {
			f.Close()
		}
	}()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("session is not regular file")
	}
	if err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.New("session is locked by another instance")
	}
	s := &Store{file: f, Path: path, Metadata: Metadata{Version, root, model}}
	if st.Size() == 0 {
		if err = f.Chmod(0600); err != nil {
			return nil, err
		}
		if err = s.write(record{Type: "metadata", Metadata: &s.Metadata}); err != nil {
			return nil, err
		}
	} else if err = s.load(root); err != nil {
		return nil, err
	} else if err = f.Chmod(0600); err != nil {
		return nil, err
	}
	ok = true
	return s, nil
}
func decode(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}
func (s *Store) load(root string) error {
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	sc := bufio.NewReader(s.file)
	var line []byte
	var offset int64
	n := 0
	for {
		part, err := sc.ReadSlice('\n')
		line = append(line, part...)
		// Permit JSON escaping of the bounded 4 MiB model response.
		if len(line) > 32<<20 {
			return errors.New("session record too large")
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			if len(line) > 0 {
				if n == 0 {
					return errors.New("incomplete session metadata")
				}
				if e := s.file.Truncate(offset); e != nil {
					return e
				}
				if e := s.file.Sync(); e != nil {
					return e
				}
				s.Warnings = append(s.Warnings, "recovered incomplete trailing record; truncated to last complete line")
			}
			break
		}
		if err != nil {
			return err
		}
		var rec record
		// encoding/json otherwise silently replaces invalid UTF-8 bytes.
		if !utf8.Valid(line) {
			return fmt.Errorf("corrupt session line %d: invalid UTF-8", n+1)
		}
		if err = decode(line, &rec); err != nil {
			return fmt.Errorf("corrupt session line %d: %w", n+1, err)
		}
		if n == 0 {
			if rec.Type != "metadata" || rec.Metadata.Version != Version || rec.Metadata.Workdir != root || rec.Metadata.Model == "" {
				return errors.New("invalid session metadata/version or workdir mismatch")
			}
			s.Metadata = *rec.Metadata
		} else {
			switch rec.Type {
			case "message":
				s.messages = append(s.messages, *rec.Message)
			case "compaction":
				// Validate against history at this record's position. Later tool
				// results must not make a checkpoint created with pending calls valid.
				if err := s.validateCompaction(*rec.Compaction); err != nil {
					return fmt.Errorf("invalid compaction at session line %d: %w", n+1, err)
				}
				s.compaction = rec.Compaction
			default:
				return errors.New("invalid session record after metadata")
			}
		}
		offset += int64(len(line))
		line = nil
		n++
	}
	if n == 0 {
		return errors.New("missing metadata")
	}
	if _, err := validate(s.messages); err != nil {
		return err
	}
	_, err := s.file.Seek(0, io.SeekEnd)
	return err
}
func validate(messages []deepseek.Message) ([]deepseek.ToolCall, error) {
	var pending []deepseek.ToolCall
	for i, m := range messages {
		if len(pending) > 0 {
			if m.Role != "tool" || len(m.ToolCalls) > 0 || m.ToolCallID != pending[0].ID {
				return nil, errors.New("unpaired or out-of-order tool result")
			}
			pending = pending[1:]
			continue
		}
		if m.ToolCallID != "" {
			return nil, errors.New("unexpected tool_call_id")
		}
		switch m.Role {
		case "system":
			if i != 0 || len(m.ToolCalls) > 0 {
				return nil, errors.New("invalid system message")
			}
		case "user":
			if len(m.ToolCalls) > 0 {
				return nil, errors.New("user has tool calls")
			}
		case "assistant":
			used := map[string]bool{}
			if len(m.ToolCalls) > 16 {
				return nil, errors.New("too many tool calls")
			}
			for _, c := range m.ToolCalls {
				var obj map[string]json.RawMessage
				if c.ID == "" || used[c.ID] || c.Type != "function" || c.Function.Name == "" || json.Unmarshal([]byte(c.Function.Arguments), &obj) != nil || obj == nil {
					return nil, errors.New("invalid saved tool call")
				}
				used[c.ID] = true
				pending = append(pending, c)
			}
		default:
			return nil, errors.New("invalid message role or orphan tool result")
		}
	}
	return pending, nil
}
func clone(ms []deepseek.Message) []deepseek.Message {
	out := append([]deepseek.Message(nil), ms...)
	for i := range out {
		out[i].ToolCalls = append([]deepseek.ToolCall(nil), out[i].ToolCalls...)
	}
	return out
}
func (s *Store) Load() []deepseek.Message { return clone(s.messages) }

// LatestCompaction returns an independent snapshot, or nil when none exists.
func (s *Store) LatestCompaction() *Compaction {
	if s.compaction == nil {
		return nil
	}
	c := *s.compaction
	return &c
}

func (s *Store) validateCompaction(c Compaction) error {
	if c.Version != 1 {
		return errors.New("unsupported compaction version")
	}
	if c.Summary == "" || !utf8.ValidString(c.Summary) || strings.ContainsRune(c.Summary, '\x00') || len(c.Summary) > 32<<10 {
		return errors.New("invalid compaction summary")
	}
	if c.ThroughMessage <= 1 || c.ThroughMessage > len(s.messages) {
		return errors.New("compaction boundary outside existing messages")
	}
	if s.compaction != nil && c.ThroughMessage <= s.compaction.ThroughMessage {
		return errors.New("compaction boundary must strictly advance")
	}
	pending, err := validate(s.messages)
	if err != nil {
		return err
	}
	if len(pending) != 0 {
		return errors.New("cannot compact with pending tool calls")
	}
	pending, err = validate(s.messages[:c.ThroughMessage])
	if err != nil {
		return err
	}
	if len(pending) != 0 {
		return errors.New("compaction boundary splits a tool batch")
	}
	if c.ThroughMessage < len(s.messages) && s.messages[c.ThroughMessage].Role == "tool" {
		return errors.New("compaction suffix starts with an orphan tool result")
	}
	return nil
}

// AppendCompaction preserves the original history and publishes the checkpoint
// only after its complete record has been written and synced.
func (s *Store) AppendCompaction(c Compaction) error {
	if s.failed || s.file == nil {
		return errors.New("session is closed or failed")
	}
	if err := s.validateCompaction(c); err != nil {
		return err
	}
	if err := s.write(record{Type: "compaction", Compaction: &c}); err != nil {
		return err
	}
	s.compaction = &c
	return nil
}

func (s *Store) Pending() []deepseek.ToolCall {
	p, _ := validate(s.messages)
	return append([]deepseek.ToolCall(nil), p...)
}
func (s *Store) write(rec record) error {
	if s.failed || s.file == nil {
		return errors.New("session is closed or failed")
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	n, err := s.file.Write(b)
	if err == nil && n != len(b) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = s.file.Sync()
	}
	if err != nil {
		s.failed = true
	}
	return err
}
func (s *Store) Append(m deepseek.Message) error {
	if s.failed || s.file == nil {
		return errors.New("session is closed or failed")
	}
	next := append(clone(s.messages), m)
	if _, err := validate(next); err != nil {
		return err
	}
	if err := s.write(record{Type: "message", Message: &m}); err != nil {
		return err
	}
	s.messages = clone(next)
	return nil
}
func (s *Store) Close() error {
	if s.file == nil {
		return nil
	}
	f := s.file
	s.file = nil
	// Close releases the lock without an unlock-before-close window.
	return f.Close()
}
