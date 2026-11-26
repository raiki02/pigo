package session

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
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
