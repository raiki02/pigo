package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pigo/internal/agent"
	"pigo/internal/deepseek"
	"pigo/internal/session"
)

func TestCLIActualSessionProtection(t *testing.T) {
	for _, location := range []string{"explicit", "default hardlink"} {
		for _, name := range []string{"write", "edit"} {
			t.Run(location+"/"+name, func(t *testing.T) {
				dir := t.TempDir()
				path := ""
				if location == "explicit" {
					path = filepath.Join(dir, "active.jsonl")
				}
				store, err := session.Open(path, dir, "m")
				if err != nil {
					t.Fatal(err)
				}
				path = store.Path
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				target := path
				if location == "default hardlink" {
					target = filepath.Join(dir, "alias.jsonl")
					if err := os.Link(path, target); err != nil {
						t.Fatal(err)
					}
				}
				target, err = filepath.Rel(dir, target)
				if err != nil {
					t.Fatal(err)
				}
				var count atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var req deepseek.Request
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if count.Add(1) == 1 {
						a := map[string]any{"path": target, "content": "overwritten"}
						if name == "edit" {
							a = map[string]any{"path": target, "old_text": "metadata", "new_text": "overwritten"}
						}
						args, _ := json.Marshal(a)
						chunk := map[string]any{"choices": []any{map[string]any{
							"index": 0, "finish_reason": "tool_calls",
							"delta": map[string]any{"tool_calls": []any{map[string]any{
								"index": 0, "id": "w", "type": "function",
								"function": deepseek.FunctionCall{Name: name, Arguments: string(args)},
							}}},
						}}}
						b, _ := json.Marshal(chunk)
						fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
					} else {
						last := req.Messages[len(req.Messages)-1]
						if last.Role != "tool" || last.ToolCallID != "w" || !strings.Contains(last.Content, "session file is protected") {
							t.Errorf("missing protected tool result: %+v", last)
						}
						stop(w)
					}
				}))
				defer srv.Close()
				var out, errout bytes.Buffer
				code := run([]string{"-workdir", dir, "-session", path, "-prompt", "offline fixture", "-yes"},
					strings.NewReader(""), &out, &errout, envFor(srv.URL), nil)
				if code != 0 || count.Load() != 2 {
					t.Fatal(code, count.Load(), errout.String())
				}
				store, err = session.Open(path, dir, "m")
				if err != nil {
					t.Fatal("session corrupted or lock leaked:", err)
				}
				defer store.Close()
				if len(store.Pending()) != 0 || len(store.Load()) != 5 {
					t.Fatal("invalid persisted history", store.Load())
				}
			})
		}
	}
}

func TestCLIWrongSessionKeepsPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "script.sh")
	content := []byte("#!/bin/sh\nexit 0\n")
	if err := os.WriteFile(path, content, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0755); err != nil {
		t.Fatal(err)
	}
	var out, errout bytes.Buffer
	code := run([]string{"-workdir", dir, "-session", path, "-prompt", "offline fixture"},
		strings.NewReader(""), &out, &errout, envFor("http://127.0.0.1:1"), nil)
	if code != 1 || !strings.Contains(errout.String(), "corrupt session") {
		t.Fatal(code, errout.String())
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, content) || st.Mode().Perm() != 0755 {
		t.Fatalf("wrong -session changed file: mode=%o, error=%v", st.Mode().Perm(), err)
	}
}

func envFor(url string) func(string) string {
	return func(k string) string {
		return map[string]string{"DEEPSEEK_API_KEY": "fake", "DEEPSEEK_BASE_URL": url}[k]
	}
}
func stop(w http.ResponseWriter) {
	fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
}
func TestCLICommandsAndArgs(t *testing.T) {
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); stop(w) }))
	defer s.Close()
	for _, input := range []string{"/help\n/exit\n", "", "hello", "/help\n" + strings.Repeat("x", agent.MaxInput+1) + "\n/exit\n"} {
		var out, errout bytes.Buffer
		code := run([]string{"-workdir", t.TempDir()}, strings.NewReader(input), &out, &errout, envFor(s.URL), nil)
		if code != 0 {
			t.Fatal(code, errout.String())
		}
	}
	if requests.Load() != 1 {
		t.Fatal(requests.Load())
	}
	var out bytes.Buffer
	if code := run([]string{"-max-steps", "0"}, strings.NewReader(""), &out, &out, envFor(s.URL), nil); code != 2 {
		t.Fatal(code)
	}
	if code := run([]string{"-help"}, strings.NewReader(""), &out, &out, func(string) string { return "" }, nil); code != 0 {
		t.Fatal(code)
	}
	b := bufio.NewReader(strings.NewReader(strings.Repeat("x", agent.MaxInput) + "\r\nnext\n"))
	line, err := readLine(b)
	if err != nil || len(line) != agent.MaxInput {
		t.Fatal(len(line), err)
	}
	line, err = readLine(b)
	if line != "next" || err != nil {
		t.Fatal(line, err)
	}
}
func TestCLIAuthorizationAndResume(t *testing.T) {
	for _, tc := range []struct {
		prompt, yes bool
		input       string
		allowed     bool
	}{
		{true, false, "", false}, {true, true, "", true}, {false, false, "task\nn\n/exit\n", false}, {false, false, "task\ny\n/exit\n", true},
	} {
		var count atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req deepseek.Request
			json.NewDecoder(r.Body).Decode(&req)
			if count.Add(1) == 1 {
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"w\",\"type\":\"function\",\"function\":{\"name\":\"write\",\"arguments\":\"{\\\"path\\\":\\\"file\\\",\\\"content\\\":\\\"ok\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			} else {
				stop(w)
			}
		}))
		dir := t.TempDir()
		args := []string{"-workdir", dir}
		if tc.prompt {
			args = append(args, "-prompt", "task")
		}
		if tc.yes {
			args = append(args, "-yes")
		}
		var out, errout bytes.Buffer
		code := run(args, strings.NewReader(tc.input), &out, &errout, envFor(s.URL), nil)
		if code != 0 {
			t.Fatal(errout.String())
		}
		_, err := os.Stat(filepath.Join(dir, "file"))
		if (err == nil) != tc.allowed {
			t.Fatal(tc, err, errout.String())
		}
		if !strings.Contains(out.String(), "answer") {
			t.Fatal(out.String())
		}
		paths, _ := filepath.Glob(filepath.Join(dir, ".pigo/sessions/*.jsonl"))
		if len(paths) != 1 {
			t.Fatal(paths)
		}
		code = run([]string{"-workdir", dir, "-session", paths[0]}, strings.NewReader("/exit\n"), &out, &errout, envFor(s.URL), nil)
		if code != 0 {
			t.Fatal("resume", errout.String())
		}
		s.Close()
	}
}
func TestCLICancelAndRecover(t *testing.T) {
	for _, single := range []bool{true, false} {
		started := make(chan struct{}, 1)
		var calls atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			if calls.Add(1) == 1 {
				started <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-time.After(time.Second):
				}
			} else {
				stop(w)
			}
		}))
		signals := make(chan os.Signal, 2)
		dir := t.TempDir()
		args := []string{"-workdir", dir}
		input := strings.NewReader("first\nsecond\n/exit\n")
		if single {
			args = append(args, "-prompt", "first")
		}
		var out, errout bytes.Buffer
		go func() { <-started; signals <- os.Interrupt }()
		code := run(args, input, &out, &errout, envFor(s.URL), signals)
		if single && code != 1 || !single && (code != 0 || calls.Load() != 2) {
			t.Fatal(single, code, calls.Load(), errout.String())
		}
		if !strings.Contains(errout.String(), "Turn stopped") {
			t.Fatal(errout.String())
		}
		paths, _ := filepath.Glob(filepath.Join(dir, ".pigo/sessions/*.jsonl"))
		store, err := session.Open(paths[0], dir, "m")
		if err != nil {
			t.Fatal("lock leaked", err)
		}
		store.Close()
		s.Close()
	}
}
func TestIdleSignal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	state := &signalState{rootCancel: cancel}
	state.handle(os.Interrupt)
	if ctx.Err() == nil {
		t.Fatal("idle did not exit")
	}
}
