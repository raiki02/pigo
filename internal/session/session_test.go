package session

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"pigo/internal/deepseek"
)

func TestToolIDsScopedToAssistantBatch(t *testing.T) {
	dir := t.TempDir()
	s, err := Open("", dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	path := s.Path
	call := deepseek.ToolCall{ID: "call_0", Type: "function", Function: deepseek.FunctionCall{Name: "read", Arguments: `{"path":"x"}`}}
	other := call
	other.ID = "call_1"
	for round := 0; round < 2; round++ {
		if err := s.Append(deepseek.Message{Role: "assistant", ToolCalls: []deepseek.ToolCall{call, call}}); err == nil {
			t.Fatal("accepted duplicate IDs in one batch")
		}
		if err := s.Append(deepseek.Message{Role: "assistant", ToolCalls: []deepseek.ToolCall{call, other}}); err != nil {
			t.Fatal(err)
		}
		if err := s.Append(deepseek.Message{Role: "tool", ToolCallID: other.ID, Content: "wrong order"}); err == nil {
			t.Fatal("accepted out-of-order result")
		}
		for _, c := range []deepseek.ToolCall{call, other} {
			if err := s.Append(deepseek.Message{Role: "tool", ToolCallID: c.ID, Content: "ok"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path, dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(s.Load()) != 6 || len(s.Pending()) != 0 {
		t.Fatal("repeated IDs did not survive recovery")
	}
}

func openCompactionTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open("", dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, dir
}

func appendTestMessages(t *testing.T, s *Store, messages ...deepseek.Message) {
	t.Helper()
	for _, m := range messages {
		if err := s.Append(m); err != nil {
			t.Fatal(err)
		}
	}
}

func compactionTestHistory() []deepseek.Message {
	call := deepseek.ToolCall{ID: "reused", Type: "function", Function: deepseek.FunctionCall{Name: "read", Arguments: `{"path":"x"}`}}
	return []deepseek.Message{
		{Role: "system", Content: "original system\n规则"},
		{Role: "user", Content: "first"},
		{Role: "assistant", ToolCalls: []deepseek.ToolCall{call}},
		{Role: "tool", ToolCallID: call.ID, Content: "first result"},
		{Role: "assistant", ToolCalls: []deepseek.ToolCall{call}},
		{Role: "tool", ToolCallID: call.ID, Content: "second result"},
		{Role: "assistant", Content: "done"},
	}
}

func TestCompactionRoundTripPreservesOriginalLog(t *testing.T) {
	s, dir := openCompactionTestStore(t)
	if s.LatestCompaction() != nil {
		t.Fatal("new session has checkpoint")
	}
	history := compactionTestHistory()
	appendTestMessages(t, s, history[:4]...)
	original, err := os.ReadFile(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	first := Compaction{Version: 1, ThroughMessage: 4, Summary: "first summary"}
	if err := s.AppendCompaction(first); err != nil {
		t.Fatal(err)
	}
	first.Summary = "caller mutation"
	snapshot := s.LatestCompaction()
	if snapshot.Summary != "first summary" {
		t.Fatal("append retained caller state")
	}
	snapshot.Version = 99
	snapshot.ThroughMessage = 999
	snapshot.Summary = "snapshot mutation"
	if got := s.LatestCompaction(); got.Version != 1 || got.ThroughMessage != 4 || got.Summary != "first summary" {
		t.Fatal("snapshot mutation changed store", got)
	}
	appendTestMessages(t, s, history[4:]...)
	latest := Compaction{Version: 1, ThroughMessage: 6, Summary: "merged summary 中文"}
	if err := s.AppendCompaction(latest); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s.Load(), history) || len(s.Pending()) != 0 {
		t.Fatal("checkpoint changed original history or pairing")
	}
	loaded := s.Load()
	loaded[0].Content = "changed"
	loaded[2].ToolCalls[0].ID = "changed"
	if !reflect.DeepEqual(s.Load(), history) {
		t.Fatal("Load is not a deep copy")
	}
	path := s.Path
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(path)
	if err != nil || !bytes.HasPrefix(log, original) {
		t.Fatalf("original log prefix changed: %v", err)
	}
	var restoredMessages []deepseek.Message
	var checkpoints int
	for _, line := range bytes.Split(bytes.TrimSuffix(log, []byte("\n")), []byte("\n")) {
		var rec record
		if err := decode(line, &rec); err != nil {
			t.Fatal(err)
		}
		switch rec.Type {
		case "metadata":
			if rec.Metadata.Version != 1 {
				t.Fatal("metadata version changed")
			}
		case "message":
			restoredMessages = append(restoredMessages, *rec.Message)
		case "compaction":
			checkpoints++
		}
	}
	if checkpoints != 2 || !reflect.DeepEqual(restoredMessages, history) {
		t.Fatal("checkpoint duplicated or replaced original message records")
	}
	reopened, err := Open(path, dir, "other")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if !reflect.DeepEqual(reopened.Load(), history) || *reopened.LatestCompaction() != latest || reopened.Metadata.Model != "m" {
		t.Fatal("checkpoint/history restore differs")
	}
	if _, err := Open(path, dir, "m"); err == nil {
		t.Fatal("checkpoint session lost lock")
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("checkpoint session permissions: %v", err)
	}
}

func TestAppendCompactionValidation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		c        Compaction
		count    int
		previous bool
		wantOK   bool
	}{
		{"zero version", Compaction{0, 2, "summary"}, 7, false, false},
		{"unknown version", Compaction{2, 2, "summary"}, 7, false, false},
		{"empty summary", Compaction{1, 2, ""}, 7, false, false},
		{"invalid UTF8", Compaction{1, 2, string([]byte{0xff})}, 7, false, false},
		{"NUL", Compaction{1, 2, "a\x00b"}, 7, false, false},
		{"summary at byte limit", Compaction{1, 2, strings.Repeat("界", 10922) + "ab"}, 7, false, true},
		{"summary above byte limit", Compaction{1, 2, strings.Repeat("界", 10923)}, 7, false, false},
		{"negative count", Compaction{1, -1, "summary"}, 7, false, false},
		{"zero count", Compaction{1, 0, "summary"}, 7, false, false},
		{"system only", Compaction{1, 1, "summary"}, 7, false, false},
		{"minimum count", Compaction{1, 2, "summary"}, 7, false, true},
		{"all messages", Compaction{1, 7, "summary"}, 7, false, true},
		{"future count", Compaction{1, 8, "summary"}, 7, false, false},
		{"split first batch", Compaction{1, 3, "summary"}, 7, false, false},
		{"split reused ID batch", Compaction{1, 5, "summary"}, 7, false, false},
		{"between reused ID batches", Compaction{1, 4, "summary"}, 7, false, true},
		{"global pending in suffix", Compaction{1, 2, "summary"}, 3, false, false},
		{"global pending at boundary", Compaction{1, 3, "summary"}, 3, false, false},
		{"repeated boundary", Compaction{1, 4, "summary"}, 7, true, false},
		{"backward boundary", Compaction{1, 2, "summary"}, 7, true, false},
		{"forward boundary", Compaction{1, 6, "summary"}, 7, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := openCompactionTestStore(t)
			appendTestMessages(t, s, compactionTestHistory()[:tc.count]...)
			if tc.previous {
				if err := s.AppendCompaction(Compaction{1, 4, "previous"}); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(s.Path)
			if err != nil {
				t.Fatal(err)
			}
			old := s.LatestCompaction()
			err = s.AppendCompaction(tc.c)
			if (err == nil) != tc.wantOK {
				t.Fatalf("AppendCompaction: %v, want success %v", err, tc.wantOK)
			}
			if !tc.wantOK {
				after, err := os.ReadFile(s.Path)
				if err != nil || !bytes.Equal(before, after) || !reflect.DeepEqual(old, s.LatestCompaction()) || s.failed {
					t.Fatalf("validation failure changed disk/state: %v", err)
				}
			}
			// Every accepted boundary/summary must also pass replay validation.
			path := s.Path
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(path, dir, "m")
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if tc.wantOK && *reopened.LatestCompaction() != tc.c {
				t.Fatal("checkpoint failed to round-trip")
			}
		})
	}
}

func TestCompactionReplayAtOriginalPosition(t *testing.T) {
	for _, tc := range []struct {
		name              string
		position, through int
	}{
		{"future messages cannot legitimize boundary", 2, 4},
		{"future completion cannot clear global pending suffix", 3, 2},
		{"future completion cannot clear pending prefix", 3, 3},
		{"future reused ID completion cannot clear pending", 5, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := openCompactionTestStore(t)
			history := compactionTestHistory()
			appendTestMessages(t, s, history[:tc.position]...)
			// Bypass AppendCompaction to inject a complete invalid disk record.
			c := Compaction{1, tc.through, "invalid at creation"}
			if err := s.write(record{Type: "compaction", Compaction: &c}); err != nil {
				t.Fatal(err)
			}
			appendTestMessages(t, s, history[tc.position:]...)
			if _, err := validate(s.Load()); err != nil || len(s.Pending()) != 0 {
				t.Fatal("test requires valid, complete final history")
			}
			path := s.Path
			s.Close()
			if restored, err := Open(path, dir, "m"); err == nil {
				restored.Close()
				t.Fatal("future messages legitimized invalid checkpoint")
			}
		})
	}
}

func TestMalformedCompactionRecords(t *testing.T) {
	for _, payload := range []string{
		`{"type":"compaction"}`,
		`{"type":"compaction","compaction":null}`,
		`{"type":"compaction","compaction":{}}`,
		`{"type":"compaction","compaction":{"version":99,"through_message":2,"summary":"s"}}`,
		`{"type":"compaction","compaction":{"version":1,"through_message":2,"summary":""}}`,
		`{"type":"compaction","compaction":{"version":1,"through_message":2,"summary":"a\u0000b"}}`,
		`{"type":"compaction","compaction":{"version":1,"through_message":2,"summary":"` + string([]byte{0xff}) + `"}}`,
		`{"type":"compaction","compaction":{"version":1,"through_message":2,"summary":"` + strings.Repeat("a", (32<<10)+1) + `"}}`,
		`{"type":"compaction","compaction":{"version":1,"through_message":0,"summary":"s"}}`,
		`{"type":"compaction","compaction":{"version":1,"through_message":2.5,"summary":"s"}}`,
		`{"type":"compaction","compaction":{"version":1,"through_message":2,"summary":"s","extra":true}}`,
		`{"type":"compaction","compaction":{"version":1,"through_message":2,"summary":"s"},"message":null}`,
		`{"type":"compaction","compaction":{"version":1,"through_message":2,"summary":"s"},"metadata":{}}`,
		`{"type":"message","message":{"role":"user","content":"x"},"compaction":null}`,
		`{"type":"message","message":{"role":"user","content":"x"},"compaction":{"version":1,"through_message":2,"summary":"s"}}`,
		`{"type":"metadata","metadata":{},"compaction":null}`,
		`{"type":"unknown","compaction":{"version":1,"through_message":2,"summary":"s"}}`,
		`{"type":"compaction","compaction":{"version":1,"through_message":2,"summary":"s"}} {}`,
		`{"type":"compaction","compaction":`,
	} {
		t.Run(payload[:min(len(payload), 100)], func(t *testing.T) {
			s, dir := openCompactionTestStore(t)
			appendTestMessages(t, s, compactionTestHistory()[:2]...)
			path := s.Path
			s.Close()
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			log := append(before, []byte(payload+"\n")...)
			// A valid later record must not hide middle corruption either.
			log = append(log, []byte("{\"type\":\"message\",\"message\":{\"role\":\"assistant\",\"content\":\"done\"}}\n")...)
			if err := os.WriteFile(path, log, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0755); err != nil {
				t.Fatal(err)
			}
			if restored, err := Open(path, dir, "m"); err == nil {
				restored.Close()
				t.Fatal("accepted malformed checkpoint record")
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(log, after) {
				t.Fatalf("complete corruption modified log: %v", err)
			}
			st, err := os.Stat(path)
			if err != nil || st.Mode().Perm() != 0755 {
				t.Fatalf("invalid checkpoint changed permissions: %v", err)
			}
		})
	}
}

func TestCompactionReplayRejectsNonadvancingBoundaries(t *testing.T) {
	for _, through := range []int{2, 4, 5} {
		t.Run(string(rune('0'+through)), func(t *testing.T) {
			s, dir := openCompactionTestStore(t)
			appendTestMessages(t, s, compactionTestHistory()...)
			if err := s.AppendCompaction(Compaction{1, 4, "first"}); err != nil {
				t.Fatal(err)
			}
			c := Compaction{1, through, "invalid"}
			if err := s.write(record{Type: "compaction", Compaction: &c}); err != nil {
				t.Fatal(err)
			}
			path := s.Path
			s.Close()
			if restored, err := Open(path, dir, "m"); err == nil {
				restored.Close()
				t.Fatal("accepted backward, repeated, or split boundary")
			}
		})
	}
}

func TestCompactionTrailingRecovery(t *testing.T) {
	for _, tail := range []string{
		`{"type":"compaction","compaction":`,
		`{"type":"compaction","compaction":{"version":1,"through_message":6,"summary":"complete JSON without newline"}}`,
	} {
		t.Run(tail, func(t *testing.T) {
			s, dir := openCompactionTestStore(t)
			history := compactionTestHistory()
			appendTestMessages(t, s, history...)
			c := Compaction{1, 4, "last durable"}
			if err := s.AppendCompaction(c); err != nil {
				t.Fatal(err)
			}
			path := s.Path
			s.Close()
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(append([]byte(nil), before...), []byte(tail)...), 0600); err != nil {
				t.Fatal(err)
			}
			restored, err := Open(path, dir, "m")
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			if len(restored.Warnings) != 1 || *restored.LatestCompaction() != c || !reflect.DeepEqual(restored.Load(), history) {
				t.Fatal("incomplete checkpoint recovery changed history/checkpoint")
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("incomplete checkpoint was not truncated: %v", err)
			}
			if err := restored.AppendCompaction(Compaction{1, 6, "after recovery"}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCompactionWriteAndSyncFailuresLeaveMemoryUnchanged(t *testing.T) {
	for _, kind := range []string{"write", "sync", "closed"} {
		t.Run(kind, func(t *testing.T) {
			s, _ := openCompactionTestStore(t)
			appendTestMessages(t, s, compactionTestHistory()...)
			if err := s.AppendCompaction(Compaction{1, 4, "previous"}); err != nil {
				t.Fatal(err)
			}
			old, history := s.LatestCompaction(), s.Load()
			switch kind {
			case "write":
				if err := s.file.Close(); err != nil {
					t.Fatal(err)
				}
			case "sync":
				reader, writer, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Close()
				defer writer.Close()
				original := s.file
				defer original.Close()
				// A small pipe write succeeds, but Sync cannot succeed on a pipe.
				s.file = writer
			case "closed":
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.AppendCompaction(Compaction{1, 6, "must not publish"}); err == nil {
				t.Fatal("accepted persistence failure")
			}
			if !reflect.DeepEqual(old, s.LatestCompaction()) || !reflect.DeepEqual(history, s.Load()) {
				t.Fatal("failed persistence changed memory")
			}
			if kind != "closed" && !s.failed {
				t.Fatal("write/Sync failure did not poison store")
			}
			if err := s.AppendCompaction(Compaction{1, 7, "retry"}); err == nil {
				t.Fatal("accepted checkpoint after failure/close")
			}
			if err := s.Append(deepseek.Message{Role: "user", Content: "retry"}); err == nil {
				t.Fatal("accepted message after failure/close")
			}
		})
	}
}

func TestCompactionRecordMetadataExclusivity(t *testing.T) {
	s, dir := openCompactionTestStore(t)
	path := s.Path
	metadata := s.Metadata
	s.Close()
	b, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	for _, extra := range []string{`,"compaction":null`, `,"message":null`, `,"compaction":{}`} {
		log := []byte(`{"type":"metadata","metadata":` + string(b) + extra + "}\n")
		if err := os.WriteFile(path, log, 0600); err != nil {
			t.Fatal(err)
		}
		if restored, err := Open(path, dir, "m"); err == nil {
			restored.Close()
			t.Fatal("accepted mixed initial metadata")
		}
	}
}

func TestOpenPermissionsAfterValidation(t *testing.T) {
	for _, kind := range []string{"script", "workdir mismatch", "valid"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "session-or-script")
			workdir := dir
			if kind == "script" {
				if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
					t.Fatal(err)
				}
			} else {
				s, err := Open(path, dir, "m")
				if err != nil {
					t.Fatal(err)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				if kind == "workdir mismatch" {
					workdir = t.TempDir()
				}
			}
			if err := os.Chmod(path, 0755); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			s, err := Open(path, workdir, "m")
			if kind == "valid" {
				if err != nil {
					t.Fatal(err)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				s.Close()
				t.Fatal("accepted invalid session")
			}
			st, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			want := os.FileMode(0755)
			if kind == "valid" {
				want = 0600
			}
			if st.Mode().Perm() != want {
				t.Fatalf("permissions: got %o, want %o", st.Mode().Perm(), want)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("file contents changed: %v", err)
			}
		})
	}
}

func TestRoundTripLockPermissions(t *testing.T) {
	dir := t.TempDir()
	s, err := Open("", dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	path := s.Path
	for _, p := range []string{filepath.Dir(path), filepath.Dir(filepath.Dir(path)), path} {
		st, _ := os.Stat(p)
		want := os.FileMode(0700)
		if p == path {
			want = 0600
		}
		if st.Mode().Perm() != want {
			t.Fatal(p, st.Mode())
		}
	}
	if _, err = Open(path, dir, "test"); err == nil {
		t.Fatal("lock conflict")
	}
	if err = s.Append(deepseek.Message{Role: "system", Content: "rules"}); err != nil {
		t.Fatal(err)
	}
	if err = s.Append(deepseek.Message{Role: "user", Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	c := deepseek.ToolCall{ID: "a", Type: "function", Function: deepseek.FunctionCall{Name: "read", Arguments: `{"path":"x"}`}}
	if err = s.Append(deepseek.Message{Role: "assistant", ToolCalls: []deepseek.ToolCall{c}}); err != nil {
		t.Fatal(err)
	}
	if len(s.Pending()) != 1 {
		t.Fatal("pending")
	}
	if err = s.Append(deepseek.Message{Role: "user", Content: "wrong"}); err == nil {
		t.Fatal("pairing")
	}
	if err = s.Append(deepseek.Message{Role: "tool", ToolCallID: "a", Content: `{"ok":true}`}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path, dir, "other")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(s.Load()) != 4 || s.Metadata.Model != "test" {
		t.Fatal(s.Load())
	}
	if _, err = Open(path, t.TempDir(), "test"); err == nil {
		t.Fatal("workdir mismatch")
	}
}

func TestCrossProcessLock(t *testing.T) {
	if os.Getenv("PIGO_TEST_LOCK_CHILD") == "1" {
		if s, err := Open(os.Getenv("PIGO_TEST_LOCK_PATH"), os.Getenv("PIGO_TEST_LOCK_DIR"), "m"); err == nil {
			s.Close()
			t.Fatal("child acquired locked session")
		}
		return
	}
	dir := t.TempDir()
	s, err := Open("", dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	child := exec.Command(os.Args[0], "-test.run=^TestCrossProcessLock$")
	child.Env = append(os.Environ(), "PIGO_TEST_LOCK_CHILD=1", "PIGO_TEST_LOCK_PATH="+s.Path, "PIGO_TEST_LOCK_DIR="+dir)
	if b, err := child.CombinedOutput(); err != nil {
		t.Fatal(string(b), err)
	}
}

func TestLargeResponseRecovery(t *testing.T) {
	dir := t.TempDir()
	s, err := Open("", dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	path := s.Path
	if err = s.Append(deepseek.Message{Role: "assistant", Content: strings.Repeat("a", 3<<20)}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path, dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(s.Load()[0].Content) != 3<<20 {
		t.Fatal("large response lost")
	}
}
func TestRecoveryCorruption(t *testing.T) {
	for _, tail := range []string{`{"type":`, "bad\n", `{"type":"message","message":{"role":"tool","content":"x","tool_call_id":"orphan"}}` + "\n"} {
		dir := t.TempDir()
		s, _ := Open("", dir, "m")
		path := s.Path
		s.Append(deepseek.Message{Role: "user", Content: "hello"})
		s.Close()
		f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		f.WriteString(tail)
		f.Close()
		s, err := Open(path, dir, "m")
		if !strings.HasSuffix(tail, "\n") {
			if err != nil || len(s.Warnings) != 1 || len(s.Load()) != 1 {
				t.Fatal(s, err)
			}
			s.Close()
		} else if err == nil {
			s.Close()
			t.Fatal("accepted corruption")
		}
	}
}
func TestInvalidRecordsAndWriteFailure(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open("", dir, "m")
	for _, m := range []deepseek.Message{
		{Role: "unknown"}, {Role: "tool", ToolCallID: "orphan"},
		{Role: "assistant", ToolCalls: []deepseek.ToolCall{{ID: "x", Type: "function", Function: deepseek.FunctionCall{Name: "read", Arguments: "{"}}}},
	} {
		if err := s.Append(m); err == nil {
			t.Fatal("accepted", m)
		}
	}
	s.file.Close()
	if err := s.Append(deepseek.Message{Role: "user", Content: "x"}); err == nil {
		t.Fatal("write failure")
	}
	if err := s.Append(deepseek.Message{Role: "user", Content: "y"}); err == nil {
		t.Fatal("poisoned")
	}
	dir2 := t.TempDir()
	x, _ := Open("", dir2, "m")
	path := x.Path
	x.Close()
	b, _ := os.ReadFile(path)
	os.WriteFile(path, []byte(strings.Replace(string(b), `"version":1`, `"version":99`, 1)), 0600)
	if _, err := Open(path, dir2, "m"); err == nil {
		t.Fatal("version")
	}
}
