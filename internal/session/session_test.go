package session

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"pigo/internal/deepseek"
)

func TestNavigationListReadOnly(t *testing.T) {
	dir := t.TempDir()
	if list, err := List(dir); err != nil || len(list) != 0 {
		t.Fatalf("missing directory: %v %v", list, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".pigo")); !os.IsNotExist(err) {
		t.Fatal("list created directory")
	}
	s, err := Open("", dir, "saved-model")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first := "第一句话\n第二行\t🙂"
	appendTestMessages(t, s, deepseek.Message{Role: "system", Content: "system"}, deepseek.Message{Role: "user", Content: first}, deepseek.Message{Role: "assistant", Content: "answer"}, deepseek.Message{Role: "user", Content: "later"})
	empty := filepath.Join(filepath.Dir(s.Path), "z-empty.jsonl")
	broken := filepath.Join(filepath.Dir(s.Path), "y-broken.jsonl")
	tail := filepath.Join(filepath.Dir(s.Path), "x-tail.jsonl")
	for path, data := range map[string][]byte{empty: nil, broken: []byte("broken\n"), tail: []byte(`{"partial"`)} {
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	os.Chmod(s.Path, 0644)
	before, _ := os.ReadFile(s.Path)
	list, err := List(dir)
	if err != nil || len(list) != 4 {
		t.Fatalf("list=%+v err=%v", list, err)
	}
	if list[0].Path != empty || list[1].Path != broken || list[1].Err == nil || list[2].Path != tail || list[2].Err != nil || list[2].HasUser {
		t.Fatalf("order/individual failures: %+v", list)
	}
	if got := list[3]; got.Err != nil || !got.HasUser || got.FirstUser != first {
		t.Fatalf("preview=%+v", got)
	}
	after, _ := os.ReadFile(s.Path)
	st, _ := os.Stat(s.Path)
	if !bytes.Equal(before, after) || st.Mode().Perm() != 0644 {
		t.Fatal("list mutated locked log")
	}
	for _, path := range []string{tail, empty} {
		st, _ := os.Stat(path)
		if st.Mode().Perm() != 0644 {
			t.Fatal("list changed permissions")
		}
	}
}

func TestNavigationResolveAndExisting(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing", "missing.jsonl")
	if s, err := OpenExisting(missing, dir); err == nil {
		s.Close()
		t.Fatal("missing target accepted")
	}
	if _, err := os.Stat(filepath.Dir(missing)); !os.IsNotExist(err) {
		t.Fatal("existing-only created parent")
	}
	s, err := Open("", dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	path := s.Path
	id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	for _, name := range []string{id, id + ".jsonl"} {
		if got, err := ResolveSession(dir, name); err != nil || got != path {
			t.Fatalf("resolve %q: %q %v", name, got, err)
		}
	}
	if other, err := OpenExisting(path, dir); err == nil {
		other.Close()
		t.Fatal("lock bypassed")
	}
	s.Close()
	restored, err := OpenExisting(path, dir)
	if err != nil {
		t.Fatal(err)
	}
	restored.Close()
	for _, name := range []string{"", ".", "..", ".jsonl", "../escape", "a/b", `a\b`, "absent"} {
		if _, err := ResolveSession(dir, name); err == nil {
			t.Fatalf("accepted ID %q", name)
		}
	}
	base := filepath.Dir(path)
	os.Symlink(path, filepath.Join(base, "link.jsonl"))
	os.Mkdir(filepath.Join(base, "directory.jsonl"), 0700)
	if err := syscall.Mkfifo(filepath.Join(base, "fifo.jsonl"), 0600); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(base, "empty.jsonl"), nil, 0600)
	for _, name := range []string{"link", "directory", "fifo"} {
		if _, err := ResolveSession(dir, name); err == nil {
			t.Fatalf("accepted nonregular %q", name)
		}
		if s, err := OpenExisting(filepath.Join(base, name+".jsonl"), dir); err == nil {
			s.Close()
			t.Fatalf("opened nonregular %q", name)
		}
	}
	if s, err := OpenExisting(filepath.Join(base, "empty.jsonl"), dir); err == nil {
		s.Close()
		t.Fatal("opened empty file")
	}
	other := t.TempDir()
	os.Symlink(filepath.Join(dir, ".pigo"), filepath.Join(other, ".pigo"))
	if _, err := List(other); err == nil {
		t.Fatal("accepted symlink directory")
	}
}

func TestNavigationPreviewTailAndDecodeBounds(t *testing.T) {
	dir := t.TempDir()
	s, err := Open("", dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	path := s.Path
	if err := s.Append(deepseek.Message{Role: "system", Content: "system"}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	prefix, _ := os.ReadFile(path)
	for _, tc := range []struct {
		name string
		tail []byte
		bad  bool
	}{
		{"incomplete user", []byte(`{"type":"message","message":{"role":"user","content":"partial"}}`), false},
		{"invalid UTF8", []byte("{\"type\":\"message\",\"message\":{\"role\":\"user\",\"content\":\"\xff\"}}\n"), true},
		{"duplicate field", []byte("{\"type\":\"message\",\"type\":\"message\",\"message\":{\"role\":\"user\",\"content\":\"x\"}}\n"), true},
		{"oversize", bytes.Repeat([]byte("x"), (32<<20)+1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := append(append([]byte(nil), prefix...), tc.tail...)
			if err := os.WriteFile(path, before, 0644); err != nil {
				t.Fatal(err)
			}
			os.Chmod(path, 0644)
			st, _ := os.Stat(path)
			list, err := List(dir)
			if err != nil || len(list) != 1 || (list[0].Err != nil) != tc.bad || list[0].HasUser {
				t.Fatalf("list=%+v err=%v", list, err)
			}
			after, _ := os.ReadFile(path)
			now, _ := os.Stat(path)
			if !bytes.Equal(before, after) || now.Mode() != st.Mode() || !now.ModTime().Equal(st.ModTime()) {
				t.Fatal("preview changed log/tail/permissions/mtime")
			}
		})
	}
}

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

func workflowStart(t *testing.T, s *Store, mode Mode) Workflow {
	t.Helper()
	if s.LatestWorkflow() != nil {
		t.Fatal("expected ready legacy/new store")
	}
	appendTestMessages(t, s, deepseek.Message{Role: "system", Content: "rules"}, deepseek.Message{Role: "user", Content: "task"})
	w := Workflow{Version: 1, TaskID: 1, Mode: mode, Phase: initialPhase(mode), UserMessage: 1}
	if err := s.AppendWorkflow(w); err != nil {
		t.Fatal(err)
	}
	return w
}

func workflowProposal(t *testing.T, s *Store, stop bool) *PlanReference {
	t.Helper()
	i := len(s.Load())
	p := &PlanReference{Kind: "assistant_stop", AssistantMessage: i}
	if stop {
		appendTestMessages(t, s, deepseek.Message{Role: "assistant", Content: "  方案\n中文 "})
	} else {
		j := i + 1
		p.Kind, p.ToolCallID, p.ToolMessage = "propose_plan", "same_id", &j
		appendTestMessages(t, s,
			deepseek.Message{Role: "assistant", Content: "not the plan", ToolCalls: []deepseek.ToolCall{{ID: p.ToolCallID, Type: "function", Function: deepseek.FunctionCall{Name: "propose_plan", Arguments: `{"plan":"  方案\n中文 "}`}}}},
			deepseek.Message{Role: "tool", ToolCallID: p.ToolCallID, Content: `{"status":"plan_received"}`})
	}
	return p
}

func TestWorkflowFinishedRequiresPostApprovalResponse(t *testing.T) {
	s, dir := openCompactionTestStore(t)
	w := workflowStart(t, s, ModePlan)
	w.Plan = workflowProposal(t, s, true)
	w.Phase = PhaseAwaitingApproval
	if err := s.AppendWorkflow(w); err != nil {
		t.Fatal(err)
	}
	w.Phase = PhaseExecuting
	if err := s.AppendWorkflow(w); err != nil {
		t.Fatal(err)
	}
	// Reopening must retain the approval's response boundary as well.
	path := s.Path
	s.Close()
	s, err := Open(path, dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	w.Phase = PhaseFinished
	if err := s.AppendWorkflow(w); err == nil {
		t.Fatal("finished reused the pre-approval plan assistant")
	}
	appendTestMessages(t, s, deepseek.Message{Role: "assistant", Content: "verified"})
	if err := s.AppendWorkflow(w); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowRoundTripAndSnapshots(t *testing.T) {
	for _, mode := range []Mode{ModeAuto, ModePlan, ModeExecute} {
		for _, stop := range []bool{false, true} {
			if stop && mode != ModePlan {
				continue
			}
			t.Run(string(mode)+"/"+map[bool]string{true: "stop", false: "tool"}[stop], func(t *testing.T) {
				s, dir := openCompactionTestStore(t)
				w := workflowStart(t, s, mode)
				if mode != ModeExecute {
					w.Plan = workflowProposal(t, s, stop)
					w.Phase = PhaseAwaitingApproval
					if err := s.AppendWorkflow(w); err != nil {
						t.Fatal(err)
					}
					want := cloneWorkflow(&w)
					// Both nested pointer levels must be independent.
					w.Plan.Kind = "mutated"
					if w.Plan.ToolMessage != nil {
						*w.Plan.ToolMessage = 999
					}
					copy := s.LatestWorkflow()
					copy.Plan.AssistantMessage = 999
					if copy.Plan.ToolMessage != nil {
						*copy.Plan.ToolMessage = 999
					}
					if !reflect.DeepEqual(s.LatestWorkflow(), want) {
						t.Fatal("workflow snapshot aliases caller/store")
					}
					w = *want
					text, err := s.PlanText(*w.Plan)
					if err != nil || text != "  方案\n中文 " {
						t.Fatalf("plan body: %q %v", text, err)
					}
					w.Phase = PhaseExecuting
					if err := s.AppendWorkflow(w); err != nil {
						t.Fatal(err)
					}
					// Recovery is permitted, but Open must not do it itself.
					path := s.Path
					s.Close()
					s, err = Open(path, dir, "other")
					if err != nil {
						t.Fatal(err)
					}
					defer s.Close()
					if s.LatestWorkflow().Phase != PhaseExecuting {
						t.Fatal("Open synthesized a recovery transition")
					}
					w.Phase = PhaseAwaitingApproval
					if err := s.AppendWorkflow(w); err != nil {
						t.Fatal(err)
					}
					w.Phase = PhaseExecuting
					if err := s.AppendWorkflow(w); err != nil {
						t.Fatal(err)
					}
				}
				appendTestMessages(t, s, deepseek.Message{Role: "assistant", Content: "done"})
				w.Phase = PhaseFinished
				if err := s.AppendWorkflow(w); err != nil {
					t.Fatal(err)
				}
				history := s.Load()
				if err := s.AppendCompaction(Compaction{1, len(history), "summary mentioning approval"}); err != nil {
					t.Fatal(err)
				}
				appendTestMessages(t, s, deepseek.Message{Role: "user", Content: "new task"})
				next := Workflow{Version: 1, TaskID: 2, Mode: ModePlan, Phase: PhasePlanning, UserMessage: len(history)}
				if err := s.AppendWorkflow(next); err != nil {
					t.Fatal(err)
				}
				next.Phase = PhaseCanceled
				if err := s.AppendWorkflow(next); err != nil {
					t.Fatal(err)
				}
				history = s.Load()
				path := s.Path
				s.Close()
				restored, err := Open(path, dir, "m")
				if err != nil {
					t.Fatal(err)
				}
				defer restored.Close()
				if restored.Metadata.Version != 1 || !reflect.DeepEqual(restored.Load(), history) || !reflect.DeepEqual(restored.LatestWorkflow(), &next) || len(restored.Pending()) != 0 || restored.LatestCompaction().ThroughMessage != len(history)-1 {
					t.Fatal("workflow changed original messages, metadata, or checkpoint count")
				}
			})
		}
	}
}

func TestParsePlanArguments(t *testing.T) {
	good := []string{`{"plan":" x "}`, `{"plan":"\u754c"}`, `{"pl\u0061n":"x"}`}
	for _, body := range []string{strings.Repeat("a", 32768), strings.Repeat("界", 10922) + "ab"} {
		b, _ := json.Marshal(map[string]string{"plan": body})
		good = append(good, string(b))
	}
	bad := []string{
		``, `{}`, `null`, `[]`, `"plan"`, `{"plan":null}`, `{"plan":1}`, `{"plan":true}`, `{"plan":{}}`, `{"plan":[]}`,
		`{"plan":""}`, `{"plan":" \t\n\u3000"}`, `{"plan":"a","extra":1}`, `{"Plan":"a"}`,
		`{"plan":"a","plan":"b"}`, `{"plan":"a","pl\u0061n":"b"}`, `{"plan":"a"} {}`, `{"plan":"a"}x`,
		`{"plan":"` + string([]byte{0xff}) + `"}`,
	}
	for _, body := range []string{strings.Repeat("a", 32769), strings.Repeat("界", 10923)} {
		b, _ := json.Marshal(map[string]string{"plan": body})
		bad = append(bad, string(b))
	}
	for _, arguments := range good {
		if _, err := ParsePlanArguments(arguments); err != nil {
			t.Fatalf("valid arguments length %d: %v", len(arguments), err)
		}
	}
	for i, arguments := range bad {
		if _, err := ParsePlanArguments(arguments); err == nil {
			t.Fatalf("invalid arguments case %d accepted", i)
		}
	}
}

func TestWorkflowTransitionMatrix(t *testing.T) {
	phases := []Phase{PhaseAutoActive, PhasePlanning, PhaseDirectExecuting, PhaseAwaitingApproval, PhaseExecuting, PhaseFinished, PhaseFailed, PhaseCanceled, "ready", "unknown"}
	for _, from := range phases[:8] {
		for _, to := range phases {
			t.Run(string(from)+"/"+string(to), func(t *testing.T) {
				s, _ := openCompactionTestStore(t)
				mode := ModePlan
				if from == PhaseAutoActive {
					mode = ModeAuto
				} else if from == PhaseDirectExecuting {
					mode = ModeExecute
				}
				w := workflowStart(t, s, mode)
				if from == PhaseAwaitingApproval || from == PhaseExecuting {
					w.Plan = workflowProposal(t, s, true)
					w.Phase = PhaseAwaitingApproval
					if err := s.AppendWorkflow(w); err != nil {
						t.Fatal(err)
					}
					if from == PhaseExecuting {
						w.Phase = from
						if err := s.AppendWorkflow(w); err != nil {
							t.Fatal(err)
						}
					}
				} else if terminal(from) {
					if from == PhaseFinished {
						// Planning must submit a plan, not finish directly.
						s.workflow.Mode, s.workflow.Phase = ModeAuto, PhaseAutoActive
						w.Mode = ModeAuto
						appendTestMessages(t, s, deepseek.Message{Role: "assistant", Content: "done"})
					}
					w.Phase = from
					if err := s.AppendWorkflow(w); err != nil {
						t.Fatal(err)
					}
				}
				want := false
				switch from {
				case PhaseAutoActive, PhasePlanning:
					want = to == PhaseAwaitingApproval || to == PhaseFailed || to == PhaseCanceled || (from == PhaseAutoActive && to == PhaseFinished)
				case PhaseDirectExecuting:
					want = terminal(to)
				case PhaseAwaitingApproval:
					want = to == PhaseExecuting || to == PhaseFailed || to == PhaseCanceled
				case PhaseExecuting:
					want = terminal(to) || to == PhaseAwaitingApproval
				}
				w.Phase = to
				if to == PhaseAwaitingApproval && w.Plan == nil && (from == PhaseAutoActive || from == PhasePlanning) {
					w.Plan = workflowProposal(t, s, false)
				}
				if to == PhaseFinished {
					appendTestMessages(t, s, deepseek.Message{Role: "assistant", Content: "done"})
				}
				before, _ := os.ReadFile(s.Path)
				old := s.LatestWorkflow()
				err := s.AppendWorkflow(w)
				if (err == nil) != want {
					t.Fatalf("transition: %v, want %v", err, want)
				}
				if !want {
					after, _ := os.ReadFile(s.Path)
					if !bytes.Equal(before, after) || !reflect.DeepEqual(old, s.LatestWorkflow()) || s.failed {
						t.Fatal("invalid transition changed disk/state")
					}
				}
			})
		}
	}
}

func TestWorkflowValidation(t *testing.T) {
	for _, kind := range []string{
		"version", "zero task", "skip task", "backward task", "mode", "snapshot mode", "snapshot input",
		"future input", "wrong role input", "negative input", "superseded input", "active replacement",
		"missing plan", "unknown kind", "future assistant", "old assistant", "wrong assistant role",
		"wrong call ID", "future tool", "negative tool", "nonadjacent tool", "mixed stop", "auto stop",
		"pending await", "pending terminal", "pending approval", "pending start", "plan on terminal", "changed approval", "finished without stop",
	} {
		t.Run(kind, func(t *testing.T) {
			s, _ := openCompactionTestStore(t)
			w := workflowStart(t, s, ModeAuto)
			w.Plan = workflowProposal(t, s, false)
			w.Phase = PhaseAwaitingApproval
			switch kind {
			case "version":
				w.Version = 99
			case "zero task":
				w.TaskID = 0
			case "skip task":
				w.TaskID = 3
			case "backward task":
				w.TaskID = -1
			case "mode":
				w.Mode = "unknown"
			case "snapshot mode":
				w.Mode = ModePlan
			case "snapshot input", "wrong role input":
				w.UserMessage = 0
			case "future input":
				w.UserMessage = 99
			case "negative input":
				w.UserMessage = -1
			case "superseded input":
				appendTestMessages(t, s, deepseek.Message{Role: "user", Content: "new"})
			case "active replacement":
				appendTestMessages(t, s, deepseek.Message{Role: "user", Content: "new"})
				w.TaskID, w.UserMessage, w.Phase, w.Plan = 2, 4, PhaseAutoActive, nil
			case "missing plan":
				w.Plan = nil
			case "unknown kind":
				w.Plan.Kind = "unknown"
			case "future assistant":
				w.Plan.AssistantMessage = 999
			case "old assistant":
				w.Plan.AssistantMessage = 0
			case "wrong assistant role":
				w.Plan.AssistantMessage = 3
			case "wrong call ID":
				w.Plan.ToolCallID = "other"
			case "future tool":
				*w.Plan.ToolMessage = 999
			case "negative tool":
				*w.Plan.ToolMessage = -1
			case "nonadjacent tool":
				*w.Plan.ToolMessage = 2
			case "mixed stop", "auto stop":
				p := workflowProposal(t, s, true)
				if kind == "mixed stop" {
					p.ToolCallID = "unexpected"
				}
				w.Plan = p
			case "pending approval", "changed approval":
				if err := s.AppendWorkflow(w); err != nil {
					t.Fatal(err)
				}
				w.Phase = PhaseExecuting
				if kind == "changed approval" {
					w.Plan.ToolCallID = "changed"
				}
			case "plan on terminal":
				w.Phase = PhaseFailed
			case "finished without stop":
				w.Phase, w.Plan = PhaseFinished, nil
			}
			if strings.HasPrefix(kind, "pending") {
				appendTestMessages(t, s, deepseek.Message{Role: "assistant", ToolCalls: []deepseek.ToolCall{{ID: "read", Type: "function", Function: deepseek.FunctionCall{Name: "read", Arguments: "{}"}}}})
				switch kind {
				case "pending terminal":
					w.Phase, w.Plan = PhaseCanceled, nil
				case "pending start":
					// No workflow exists: a pending legacy batch must not start a task.
					s.workflow = nil
					w.Phase, w.Plan = PhaseAutoActive, nil
				}
			}
			old := s.LatestWorkflow()
			before, _ := os.ReadFile(s.Path)
			if err := s.AppendWorkflow(w); err == nil {
				t.Fatal("invalid workflow accepted")
			}
			after, _ := os.ReadFile(s.Path)
			if !bytes.Equal(before, after) || !reflect.DeepEqual(old, s.LatestWorkflow()) || s.failed {
				t.Fatal("invalid workflow changed disk or memory")
			}
		})
	}
}

func TestWorkflowProposalSourceValidation(t *testing.T) {
	for _, kind := range []string{"mixed calls", "duplicate calls", "wrong function", "invalid arguments", "failure", "interrupted", "null confirmation", "duplicate status", "extra status", "trailing status", "invalid UTF8 status", "empty stop", "invalid UTF8 stop", "stop tools", "execute proposal"} {
		t.Run(kind, func(t *testing.T) {
			s, _ := openCompactionTestStore(t)
			w := workflowStart(t, s, ModePlan)
			w.Plan = workflowProposal(t, s, strings.Contains(kind, "stop"))
			w.Phase = PhaseAwaitingApproval
			i := w.Plan.AssistantMessage
			// Mutate in-memory source to test checks independently of Append's
			// ordinary protocol validation. Replay also validates whole history.
			switch kind {
			case "mixed calls", "duplicate calls", "stop tools":
				c := deepseek.ToolCall{ID: "extra", Type: "function", Function: deepseek.FunctionCall{Name: "read", Arguments: "{}"}}
				if kind == "duplicate calls" {
					c = s.messages[i].ToolCalls[0]
				}
				s.messages[i].ToolCalls = append(s.messages[i].ToolCalls, c)
			case "wrong function":
				s.messages[i].ToolCalls[0].Function.Name = "read"
			case "invalid arguments":
				s.messages[i].ToolCalls[0].Function.Arguments = `{"plan":"x","plan":"y"}`
			case "empty stop":
				s.messages[i].Content = " \n"
			case "invalid UTF8 stop":
				s.messages[i].Content = string([]byte{0xff})
			case "execute proposal":
				s.workflow.Mode, w.Mode = ModeExecute, ModeExecute
			default:
				results := map[string]string{
					"failure": `{"status":"error"}`, "interrupted": `{"status":"interrupted"}`, "null confirmation": `{"status":null}`,
					"duplicate status": `{"status":"error","status":"plan_received"}`, "extra status": `{"status":"plan_received","approved":true}`,
					"trailing status": `{"status":"plan_received"} {}`, "invalid UTF8 status": `{"status":"` + string([]byte{0xff}) + `"}`,
				}
				s.messages[*w.Plan.ToolMessage].Content = results[kind]
			}
			if err := s.AppendWorkflow(w); err == nil {
				t.Fatal("invalid proposal source accepted")
			}
		})
	}
}

func TestWorkflowWriteAndSyncFailure(t *testing.T) {
	for _, kind := range []string{"write", "sync", "closed"} {
		t.Run(kind, func(t *testing.T) {
			s, _ := openCompactionTestStore(t)
			w := workflowStart(t, s, ModeAuto)
			w.Plan = workflowProposal(t, s, false)
			w.Phase = PhaseAwaitingApproval
			old, history := s.LatestWorkflow(), s.Load()
			switch kind {
			case "write":
				s.file.Close()
			case "sync":
				reader, writer, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Close()
				defer writer.Close()
				original := s.file
				defer original.Close()
				s.file = writer
			case "closed":
				s.Close()
			}
			if err := s.AppendWorkflow(w); err == nil {
				t.Fatal("persistence failure accepted")
			}
			if !reflect.DeepEqual(old, s.LatestWorkflow()) || !reflect.DeepEqual(history, s.Load()) || (kind != "closed" && !s.failed) {
				t.Fatal("failed write/Sync published workflow")
			}
			if s.AppendWorkflow(w) == nil || s.AppendCompaction(Compaction{1, 2, "retry"}) == nil || s.Append(deepseek.Message{Role: "user"}) == nil {
				t.Fatal("failed/closed store accepted retry")
			}
		})
	}
}

func TestMalformedWorkflowRecords(t *testing.T) {
	base := `{"version":1,"task_id":1,"mode":"auto","phase":"auto_active","user_message":1}`
	payloads := []string{
		`{"type":"workflow"}`, `{"type":"workflow","workflow":null}`,
		`{"type":"workflow","workflow":` + base + `,"message":null}`,
		`{"type":"workflow","workflow":` + base + `,"metadata":{}}`,
		`{"type":"workflow","workflow":` + base + `,"compaction":null}`,
		`{"type":"message","message":{"role":"assistant","content":"x"},"workflow":null}`,
		`{"type":"metadata","metadata":{},"workflow":null}`,
		`{"type":"workflow","workflow":` + base + `,"type":"workflow"}`,
		`{"type":"workflow","workflow":` + base + `,"workflow":` + base + `}`,
		`{"type":"workflow","workflow":` + base + `} {}`,
		`{"Type":"workflow","workflow":` + base + `}`,
	}
	for _, field := range []string{"version", "task_id", "mode", "phase", "user_message"} {
		var fields map[string]json.RawMessage
		json.Unmarshal([]byte(base), &fields)
		delete(fields, field)
		b, _ := json.Marshal(fields)
		payloads = append(payloads, `{"type":"workflow","workflow":`+string(b)+`}`)
		fields[field] = json.RawMessage("null")
		b, _ = json.Marshal(fields)
		payloads = append(payloads, `{"type":"workflow","workflow":`+string(b)+`}`)
	}
	for _, body := range []string{
		strings.Replace(base, `"version":1`, `"version":99`, 1),
		strings.Replace(base, `"task_id":1`, `"task_id":1.5`, 1),
		strings.Replace(base, `"user_message":1`, `"user_message":true`, 1),
		strings.TrimSuffix(base, "}") + `,"extra":1}`,
		strings.TrimSuffix(base, "}") + `,"mode":"auto"}`,
		strings.TrimSuffix(base, "}") + `,"plan":null}`,
		strings.Replace(base, `"phase":"auto_active"`, `"phase":"unknown"`, 1),
	} {
		payloads = append(payloads, `{"type":"workflow","workflow":`+body+`}`)
	}
	for _, p := range []string{
		`{}`, `{"kind":"unknown","assistant_message":2}`,
		`{"kind":"assistant_stop"}`, `{"kind":"assistant_stop","assistant_message":null}`,
		`{"kind":"assistant_stop","assistant_message":2,"tool_call_id":""}`,
		`{"kind":"assistant_stop","assistant_message":2,"tool_message":null}`,
		`{"kind":"assistant_stop","assistant_message":2,"extra":1}`,
		`{"kind":"assistant_stop","assistant_message":2,"kind":"assistant_stop"}`,
		`{"kind":"propose_plan","assistant_message":2,"tool_call_id":"a"}`,
		`{"kind":"propose_plan","assistant_message":2,"tool_message":3}`,
		`{"kind":"propose_plan","assistant_message":2,"tool_call_id":"","tool_message":3}`,
		`{"kind":"propose_plan","assistant_message":2,"tool_call_id":"a","tool_message":null}`,
	} {
		payloads = append(payloads, `{"type":"workflow","workflow":`+strings.TrimSuffix(base, "}")+`,"plan":`+p+`}}`)
	}
	for i, payload := range payloads {
		t.Run(string(rune('A'+i)), func(t *testing.T) {
			s, dir := openCompactionTestStore(t)
			appendTestMessages(t, s, deepseek.Message{Role: "system"}, deepseek.Message{Role: "user"})
			path := s.Path
			s.Close()
			before, _ := os.ReadFile(path)
			log := append(before, []byte(payload+"\n"+`{"type":"message","message":{"role":"assistant","content":"later"}}`+"\n")...)
			if err := os.WriteFile(path, log, 0600); err != nil {
				t.Fatal(err)
			}
			os.Chmod(path, 0755)
			if restored, err := Open(path, dir, "m"); err == nil {
				restored.Close()
				t.Fatalf("accepted malformed workflow %s", payload)
			}
			after, _ := os.ReadFile(path)
			st, _ := os.Stat(path)
			if !bytes.Equal(log, after) || st.Mode().Perm() != 0755 {
				t.Fatal("complete corruption changed disk/permissions")
			}
		})
	}
}

func TestWorkflowReplayPositionAndInterruptionWindows(t *testing.T) {
	for _, window := range []string{"pending", "confirmation before await", "stop before await", "await", "future input", "future assistant", "future tool", "pending terminal"} {
		t.Run(window, func(t *testing.T) {
			s, dir := openCompactionTestStore(t)
			w := workflowStart(t, s, ModePlan)
			i, j := 2, 3
			w.Plan = &PlanReference{Kind: "propose_plan", AssistantMessage: i, ToolCallID: "same_id", ToolMessage: &j}
			w.Phase = PhaseAwaitingApproval
			valid := true
			switch window {
			case "future input":
				valid = false
				w.UserMessage, w.Plan, w.Phase = 4, nil, PhaseFailed
			case "future assistant", "future tool", "pending terminal":
				valid = false
			case "stop before await":
				workflowProposal(t, s, true)
			default:
				workflowProposal(t, s, false)
			}
			if window == "future tool" || window == "pending" || window == "pending terminal" {
				// Save assistant only; append the result later for invalid replay.
				s.messages = s.messages[:2]
				path := s.Path
				s.Close()
				b, _ := os.ReadFile(path)
				lines := bytes.SplitAfter(b, []byte("\n"))
				// metadata, two messages, workflow, then optional proposal.
				if len(lines) > 5 {
					b = bytes.Join(lines[:5], nil)
				} else {
					// The future-tool cases have not appended the assistant yet.
					c := deepseek.Message{Role: "assistant", ToolCalls: []deepseek.ToolCall{{ID: "same_id", Type: "function", Function: deepseek.FunctionCall{Name: "propose_plan", Arguments: `{"plan":"x"}`}}}}
					rec, _ := json.Marshal(record{Type: "message", Message: &c})
					b = append(b, append(rec, '\n')...)
				}
				os.WriteFile(path, b, 0600)
				var err error
				s, err = Open(path, dir, "m")
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
			}
			if !valid {
				if window == "pending terminal" {
					w.Phase, w.Plan = PhaseFailed, nil
				}
				if err := s.write(record{Type: "workflow", Workflow: &w}); err != nil {
					t.Fatal(err)
				}
				if len(s.Pending()) > 0 {
					appendTestMessages(t, s, deepseek.Message{Role: "tool", ToolCallID: "same_id", Content: `{"status":"plan_received"}`})
				} else {
					appendTestMessages(t, s, deepseek.Message{Role: "assistant", Content: "future"}, deepseek.Message{Role: "user", Content: "future input"})
				}
			} else if window == "await" {
				if err := s.AppendWorkflow(w); err != nil {
					t.Fatal(err)
				}
			}
			history, old := s.Load(), s.LatestWorkflow()
			path := s.Path
			s.Close()
			restored, err := Open(path, dir, "m")
			if !valid {
				if err == nil {
					restored.Close()
					t.Fatal("later history legalized invalid workflow")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			if !reflect.DeepEqual(history, restored.Load()) || !reflect.DeepEqual(old, restored.LatestWorkflow()) {
				t.Fatal("Open synthesized interrupted result or workflow")
			}
			if window == "pending" && len(restored.Pending()) != 1 {
				t.Fatal("Open repaired pending instead of leaving it to Agent")
			}
		})
	}
}

func TestWorkflowLegacyAndTrailingRecovery(t *testing.T) {
	for _, checkpoint := range []bool{false, true} {
		for _, tail := range []string{`{"type":"workflow","workflow":`, `{"type":"workflow","workflow":{"version":1}}`} {
			s, dir := openCompactionTestStore(t)
			appendTestMessages(t, s, compactionTestHistory()...)
			if checkpoint {
				if err := s.AppendCompaction(Compaction{1, 4, "approved in summary is not approval"}); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := os.ReadFile(s.Path)
			path, history := s.Path, s.Load()
			s.Close()
			os.WriteFile(path, append(append([]byte(nil), before...), []byte(tail)...), 0600)
			restored, err := Open(path, dir, "m")
			if err != nil {
				t.Fatal(err)
			}
			if restored.LatestWorkflow() != nil || len(restored.Warnings) != 1 || !reflect.DeepEqual(history, restored.Load()) {
				t.Fatal("legacy log acquired workflow or lost history")
			}
			after, _ := os.ReadFile(path)
			if !bytes.Equal(before, after) {
				t.Fatal("trailing workflow did not truncate to durable prefix")
			}
			appendTestMessages(t, restored, deepseek.Message{Role: "user", Content: "new task"})
			w := Workflow{Version: 1, TaskID: 1, Mode: ModeAuto, Phase: PhaseAutoActive, UserMessage: len(history)}
			if err := restored.AppendWorkflow(w); err != nil {
				t.Fatal(err)
			}
			restored.Close()
		}
	}
}
