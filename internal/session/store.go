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
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"pigo/internal/deepseek"
)

const Version = 1

const WorkflowVersion = 1

type Mode string

const (
	ModeAuto    Mode = "auto"
	ModePlan    Mode = "plan"
	ModeExecute Mode = "execute"
)

type Phase string

const (
	PhaseAutoActive       Phase = "auto_active"
	PhasePlanning         Phase = "planning"
	PhaseDirectExecuting  Phase = "direct_executing"
	PhaseAwaitingApproval Phase = "awaiting_approval"
	PhaseExecuting        Phase = "executing"
	PhaseFinished         Phase = "finished"
	PhaseFailed           Phase = "failed"
	PhaseCanceled         Phase = "canceled"
)

// PlanReference uses zero-based indexes into Load's complete original history.
// ToolMessage is a pointer so an absent index differs from index zero.
type PlanReference struct {
	Kind             string `json:"kind"`
	AssistantMessage int    `json:"assistant_message"`
	ToolCallID       string `json:"tool_call_id,omitempty"`
	ToolMessage      *int   `json:"tool_message,omitempty"`
}

// Workflow is task state, not a model message or a session mode preference.
// A nil LatestWorkflow means ready/locked, including for legacy sessions.
type Workflow struct {
	Version     int            `json:"version"`
	TaskID      int            `json:"task_id"`
	Mode        Mode           `json:"mode"`
	Phase       Phase          `json:"phase"`
	UserMessage int            `json:"user_message"`
	Plan        *PlanReference `json:"plan,omitempty"`
}

// strictObject preserves field presence and rejects duplicate keys (including
// escaped spellings), null values, case aliases, and trailing JSON.
func strictObject(b []byte, required, optional []string) (map[string]json.RawMessage, error) {
	if !utf8.Valid(b) {
		return nil, errors.New("invalid UTF-8 JSON")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return nil, errors.New("expected JSON object")
	}
	allowed := map[string]bool{}
	for _, k := range append(append([]string(nil), required...), optional...) {
		allowed[k] = true
	}
	fields := map[string]json.RawMessage{}
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return nil, err
		}
		k, ok := t.(string)
		if !ok || !allowed[k] || fields[k] != nil {
			return nil, errors.New("unknown or duplicate JSON field")
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, err
		}
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return nil, errors.New("null JSON field")
		}
		fields[k] = value
	}
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	if d.Decode(new(any)) != io.EOF {
		return nil, errors.New("trailing JSON")
	}
	for _, k := range required {
		if fields[k] == nil {
			return nil, errors.New("missing JSON field: " + k)
		}
	}
	return fields, nil
}

func (w *Workflow) UnmarshalJSON(b []byte) error {
	if _, err := strictObject(b, []string{"version", "task_id", "mode", "phase", "user_message"}, []string{"plan"}); err != nil {
		return err
	}
	type plain Workflow
	var v plain
	if err := decode(b, &v); err != nil {
		return err
	}
	*w = Workflow(v)
	return nil
}

func (p *PlanReference) UnmarshalJSON(b []byte) error {
	fields, err := strictObject(b, []string{"kind", "assistant_message"}, []string{"tool_call_id", "tool_message"})
	if err != nil {
		return err
	}
	type plain PlanReference
	var v plain
	if err := decode(b, &v); err != nil {
		return err
	}
	switch v.Kind {
	case "propose_plan":
		if fields["tool_call_id"] == nil || fields["tool_message"] == nil || v.ToolCallID == "" {
			return errors.New("incomplete propose_plan reference")
		}
	case "assistant_stop":
		if fields["tool_call_id"] != nil || fields["tool_message"] != nil {
			return errors.New("mixed plan reference fields")
		}
	default:
		return errors.New("unknown plan reference kind")
	}
	*p = PlanReference(v)
	return nil
}

// ParsePlanArguments is shared with future Agent preflight. Return the original
// decoded body, not its trimmed form; the limit applies to decoded UTF-8 bytes.
func ParsePlanArguments(arguments string) (string, error) {
	fields, err := strictObject([]byte(arguments), []string{"plan"}, nil)
	if err != nil {
		return "", fmt.Errorf("invalid propose_plan arguments: %w", err)
	}
	var plan string
	if err := decode(fields["plan"], &plan); err != nil {
		return "", errors.New("propose_plan plan must be a string")
	}
	if !utf8.ValidString(plan) || strings.TrimSpace(plan) == "" || len(plan) > 32768 {
		return "", errors.New("propose_plan plan must be nonempty UTF-8 and at most 32768 bytes")
	}
	return plan, nil
}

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
	Workflow   *Workflow         `json:"workflow,omitempty"`
}

func (r *record) UnmarshalJSON(b []byte) error {
	// Check field presence, not just non-nil pointers: mixed records with an
	// explicit null payload are invalid too.
	type plain record
	var decoded plain
	fields, err := strictObject(b, []string{"type"}, []string{"metadata", "message", "compaction", "workflow"})
	if err != nil {
		return err
	}
	if err := decode(b, &decoded); err != nil {
		return err
	}
	for _, field := range []string{"metadata", "message", "compaction", "workflow"} {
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
	case "workflow":
		if decoded.Workflow == nil {
			return errors.New("missing workflow")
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
	workflow   *Workflow
	// Messages present when the current task's starting record was synced.
	workflowStart int
	// Beginning of the current execution attempt, reset after each approval.
	// Unlike workflowStart, this must not allow the planning response to finish
	// an approved execution that has never produced its own final assistant.
	executionStart int
	failed         bool
}

func Open(path, workdir, model string) (*Store, error) {
	return open(path, workdir, model, false)
}

// OpenExisting resumes a regular file without creating a file or parent directory.
func OpenExisting(path, workdir string) (*Store, error) {
	if path == "" {
		return nil, errors.New("missing session path")
	}
	return open(path, workdir, "", true)
}

func open(path, workdir, model string, existing bool) (*Store, error) {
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
		if !existing {
			if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return nil, err
			}
		}
	}
	flags := syscall.O_RDWR | syscall.O_NOFOLLOW | syscall.O_CLOEXEC | syscall.O_NONBLOCK
	if !existing {
		flags |= syscall.O_CREAT
	}
	fd, err := syscall.Open(path, flags, 0600)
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
		if existing {
			return nil, errors.New("empty session")
		}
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

// Summary reports errors per file so a damaged log does not hide other sessions.
type Summary struct {
	ID        string
	Path      string
	FirstUser string
	HasUser   bool
	Err       error
}

// sessionDirectory validates the same directory hierarchy as Open, without writes.
func sessionDirectory(workdir string) (string, error) {
	root, err := filepath.Abs(workdir)
	if err != nil {
		return "", err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return "", errors.New("invalid workdir")
	}
	dir := root
	for _, part := range []string{".pigo", "sessions"} {
		dir = filepath.Join(dir, part)
		st, err := os.Lstat(dir)
		if err != nil {
			return "", err
		}
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return "", errors.New("session directory must not be a symlink or non-directory")
		}
	}
	return dir, nil
}

func ResolveSession(workdir, id string) (string, error) {
	name := strings.TrimSuffix(id, ".jsonl")
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return "", errors.New("invalid session ID")
	}
	dir, err := sessionDirectory(workdir)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name+".jsonl")
	st, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", errors.New("session is not regular file")
	}
	return path, nil
}

func List(workdir string) ([]Summary, error) {
	dir, err := sessionDirectory(workdir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var summaries []Summary
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		info, err := entry.Info()
		if err == nil && !info.Mode().IsRegular() {
			continue
		}
		s := Summary{ID: strings.TrimSuffix(entry.Name(), ".jsonl"), Path: filepath.Join(dir, entry.Name()), Err: err}
		if err == nil {
			s.FirstUser, s.HasUser, s.Err = firstUser(s.Path, filepath.Dir(filepath.Dir(dir)))
		}
		summaries = append(summaries, s)
	}
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].Path > summaries[j].Path })
	return summaries, nil
}

func firstUser(path, root string) (string, bool, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", false, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return "", false, errors.New("session is not regular file")
	}
	reader := bufio.NewReader(f)
	for n := 0; ; n++ {
		var line []byte
		for {
			part, e := reader.ReadSlice('\n')
			line = append(line, part...)
			if len(line) > 32<<20 {
				return "", false, errors.New("session record too large")
			}
			if e == bufio.ErrBufferFull {
				continue
			}
			err = e
			break
		}
		if err == io.EOF {
			return "", false, nil // An incomplete tail is never repaired here.
		}
		if err != nil {
			return "", false, err
		}
		var rec record
		if err := decode(line, &rec); err != nil {
			return "", false, fmt.Errorf("corrupt session line %d: %w", n+1, err)
		}
		if n == 0 {
			if rec.Type != "metadata" || rec.Metadata.Version != Version || rec.Metadata.Workdir != root || rec.Metadata.Model == "" {
				return "", false, errors.New("invalid session metadata/version or workdir mismatch")
			}
		} else if rec.Type == "metadata" {
			return "", false, errors.New("unexpected metadata")
		} else if rec.Type == "message" && rec.Message.Role == "user" {
			return rec.Message.Content, true, nil
		}
	}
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
			case "workflow":
				if err := s.validateWorkflow(*rec.Workflow); err != nil {
					return fmt.Errorf("invalid workflow at session line %d: %w", n+1, err)
				}
				s.publishWorkflow(*rec.Workflow)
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
		// Validate before the pending-result branch, which skips role dispatch.
		if m.Role != "assistant" && m.ReasoningContent != "" {
			return nil, errors.New("reasoning content is only allowed on assistant messages")
		}
		if !utf8.ValidString(m.ReasoningContent) || strings.ContainsRune(m.ReasoningContent, 0) {
			return nil, errors.New("reasoning content must be UTF-8 without NUL")
		}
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

func cloneWorkflow(w *Workflow) *Workflow {
	if w == nil {
		return nil
	}
	out := *w
	if w.Plan != nil {
		p := *w.Plan
		if p.ToolMessage != nil {
			i := *p.ToolMessage
			p.ToolMessage = &i
		}
		out.Plan = &p
	}
	return &out
}

func (s *Store) LatestWorkflow() *Workflow { return cloneWorkflow(s.workflow) }

func terminal(p Phase) bool {
	return p == PhaseFinished || p == PhaseFailed || p == PhaseCanceled
}

func initialPhase(m Mode) Phase {
	switch m {
	case ModeAuto:
		return PhaseAutoActive
	case ModePlan:
		return PhasePlanning
	case ModeExecute:
		return PhaseDirectExecuting
	}
	return ""
}

func samePlan(a, b *PlanReference) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if a.Kind != b.Kind || a.AssistantMessage != b.AssistantMessage || a.ToolCallID != b.ToolCallID {
		return false
	}
	if a.ToolMessage == nil || b.ToolMessage == nil {
		return a.ToolMessage == nil && b.ToolMessage == nil
	}
	return *a.ToolMessage == *b.ToolMessage
}

// PlanText validates a reference against the current task and complete history.
// It does not infer a stop from text or confer approval; that comes from a
// validated workflow transition. Useful for later Agent recovery/reference data.
func (s *Store) PlanText(p PlanReference) (string, error) {
	if s.workflow == nil || p.AssistantMessage < s.workflowStart || p.AssistantMessage >= len(s.messages) {
		return "", errors.New("plan assistant outside current task or existing messages")
	}
	for _, m := range s.messages[s.workflow.UserMessage+1:] {
		if m.Role == "user" {
			return "", errors.New("plan belongs to a superseded task")
		}
	}
	m := s.messages[p.AssistantMessage]
	if m.Role != "assistant" || m.ToolCallID != "" {
		return "", errors.New("plan source is not assistant")
	}
	switch p.Kind {
	case "assistant_stop":
		if s.workflow.Mode != ModePlan || p.ToolCallID != "" || p.ToolMessage != nil || len(m.ToolCalls) != 0 || !utf8.ValidString(m.Content) || strings.TrimSpace(m.Content) == "" {
			return "", errors.New("invalid planning assistant_stop source")
		}
		return m.Content, nil
	case "propose_plan":
		if s.workflow.Mode != ModeAuto && s.workflow.Mode != ModePlan {
			return "", errors.New("propose_plan not allowed in task mode")
		}
		if len(m.ToolCalls) != 1 || p.ToolMessage == nil || *p.ToolMessage != p.AssistantMessage+1 || *p.ToolMessage >= len(s.messages) {
			return "", errors.New("propose_plan requires a unique call and existing adjacent result")
		}
		c := m.ToolCalls[0]
		if c.ID == "" || c.ID != p.ToolCallID || c.Type != "function" || c.Function.Name != "propose_plan" {
			return "", errors.New("invalid propose_plan call identity")
		}
		plan, err := ParsePlanArguments(c.Function.Arguments)
		if err != nil {
			return "", err
		}
		result := s.messages[*p.ToolMessage]
		if result.Role != "tool" || result.ToolCallID != c.ID || len(result.ToolCalls) != 0 {
			return "", errors.New("invalid propose_plan tool result")
		}
		fields, err := strictObject([]byte(result.Content), []string{"status"}, nil)
		if err != nil {
			return "", errors.New("invalid plan_received confirmation")
		}
		var status string
		if decode(fields["status"], &status) != nil || status != "plan_received" {
			return "", errors.New("tool result did not confirm plan_received")
		}
		return plan, nil
	default:
		return "", errors.New("unknown plan reference kind")
	}
}

func (s *Store) validateWorkflow(w Workflow) error {
	if w.Version != WorkflowVersion {
		return errors.New("unsupported workflow version")
	}
	if w.TaskID <= 0 || initialPhase(w.Mode) == "" {
		return errors.New("invalid workflow task ID or mode")
	}
	pending, err := validate(s.messages)
	if err != nil {
		return err
	}
	if len(pending) != 0 {
		return errors.New("cannot transition workflow with pending tool calls")
	}
	if w.UserMessage < 0 || w.UserMessage >= len(s.messages) || s.messages[w.UserMessage].Role != "user" {
		return errors.New("workflow input must reference an existing user message")
	}
	for _, m := range s.messages[w.UserMessage+1:] {
		if m.Role == "user" {
			return errors.New("workflow input is not current task")
		}
	}
	old := s.workflow
	if old == nil || w.TaskID != old.TaskID {
		next := 1
		if old != nil {
			if !terminal(old.Phase) || w.UserMessage <= old.UserMessage {
				return errors.New("previous task must terminate before replacement")
			}
			next = old.TaskID + 1
		}
		if w.TaskID != next || w.Phase != initialPhase(w.Mode) || w.Plan != nil || w.UserMessage != len(s.messages)-1 {
			return errors.New("invalid task start, sequence, or plan")
		}
		return nil
	}
	if w.Mode != old.Mode || w.UserMessage != old.UserMessage {
		return errors.New("task mode and input snapshots are immutable")
	}
	allowed := false
	switch old.Phase {
	case PhaseAutoActive, PhasePlanning:
		allowed = w.Phase == PhaseAwaitingApproval || w.Phase == PhaseFailed || w.Phase == PhaseCanceled || (old.Phase == PhaseAutoActive && w.Phase == PhaseFinished)
	case PhaseDirectExecuting:
		allowed = terminal(w.Phase)
	case PhaseAwaitingApproval:
		allowed = w.Phase == PhaseExecuting || w.Phase == PhaseFailed || w.Phase == PhaseCanceled
	case PhaseExecuting:
		// Interrupted approved execution may return to await for reapproval.
		allowed = terminal(w.Phase) || w.Phase == PhaseAwaitingApproval
	}
	if !allowed {
		return errors.New("illegal workflow phase transition")
	}
	if old.Plan != nil {
		if !samePlan(old.Plan, w.Plan) {
			return errors.New("current plan reference is immutable")
		}
	} else if w.Phase != PhaseAwaitingApproval && w.Plan != nil {
		return errors.New("plan may only be introduced by awaiting_approval")
	}
	if w.Phase == PhaseAwaitingApproval || w.Phase == PhaseExecuting {
		if w.Plan == nil {
			return errors.New("approval requires a complete current plan")
		}
	}
	if w.Plan != nil {
		if _, err := s.PlanText(*w.Plan); err != nil {
			return err
		}
		if old.Plan == nil {
			if w.Plan.Kind == "assistant_stop" && old.Phase != PhasePlanning {
				return errors.New("assistant_stop submission requires planning")
			}
			last := w.Plan.AssistantMessage
			if w.Plan.ToolMessage != nil {
				last = *w.Plan.ToolMessage
			}
			if last != len(s.messages)-1 {
				return errors.New("submission must reference the latest completed response")
			}
		}
	}
	if w.Phase == PhaseFinished {
		m := s.messages[len(s.messages)-1]
		if len(s.messages) <= s.executionStart || m.Role != "assistant" || len(m.ToolCalls) != 0 {
			return errors.New("finished requires a final assistant without tools")
		}
	}
	return nil
}

func (s *Store) publishWorkflow(w Workflow) {
	if s.workflow == nil || s.workflow.TaskID != w.TaskID {
		s.workflowStart = len(s.messages)
		s.executionStart = len(s.messages)
	}
	if w.Phase == PhaseExecuting {
		s.executionStart = len(s.messages)
	}
	s.workflow = cloneWorkflow(&w)
}

// AppendWorkflow validates at the current log position, Syncs, then publishes.
// No recovery transitions, messages, or tool execution are synthesized here.
func (s *Store) AppendWorkflow(w Workflow) error {
	if s.failed || s.file == nil {
		return errors.New("session is closed or failed")
	}
	w = *cloneWorkflow(&w)
	if err := s.validateWorkflow(w); err != nil {
		return err
	}
	if err := s.write(record{Type: "workflow", Workflow: &w}); err != nil {
		return err
	}
	s.publishWorkflow(w)
	return nil
}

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
