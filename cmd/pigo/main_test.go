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
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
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

const privateSummary = "PRIVATE_SUMMARY_MUST_NOT_REACH_TERMINAL"

func seedCompactSession(t *testing.T, dir string, size int) (string, []deepseek.Message) {
	t.Helper()
	s, err := session.Open(filepath.Join(dir, "history.jsonl"), dir, "fixture-model")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, m := range []deepseek.Message{
		{Role: "system", Content: "original system snapshot"},
		{Role: "user", Content: strings.Repeat("u", size)},
		{Role: "assistant", Content: strings.Repeat("a", size)},
	} {
		if err := s.Append(m); err != nil {
			t.Fatal(err)
		}
	}
	return s.Path, s.Load()
}

func compactArgs(dir, path string) []string {
	return []string{"-workdir", dir, "-session", path, "-compact-trigger", "20000", "-compact-target", "8000"}
}

func summaryStop(w http.ResponseWriter) {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"delta": map[string]string{"content": privateSummary}, "finish_reason": "stop",
	}}})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
}

func checkPrivateOutput(t *testing.T, out, errout *bytes.Buffer) {
	t.Helper()
	if strings.Contains(out.String()+errout.String(), privateSummary) {
		t.Fatal("summary leaked to terminal")
	}
}

func TestCLICompactionHelpAndNoop(t *testing.T) {
	for _, help := range []bool{true, false} {
		dir := t.TempDir()
		var out, errout bytes.Buffer
		args, input := []string{"-h"}, ""
		if !help {
			args, input = []string{"-workdir", dir}, "/help\n/compact\n/exit\n"
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("help/no-op contacted model")
			w.WriteHeader(500)
		}))
		code := run(args, strings.NewReader(input), &out, &errout, envFor(srv.URL), nil)
		srv.Close()
		if code != 0 {
			t.Fatal(code, errout.String())
		}
		for _, text := range []string{"/compact", "-auto-compact", "-compact-trigger", "-compact-target", "786432", "524288", "cost"} {
			if !strings.Contains(out.String(), text) {
				t.Fatalf("missing %q in help: %s", text, out.String())
			}
		}
		if !help {
			if !strings.Contains(errout.String(), "no new completed history") {
				t.Fatal(errout.String())
			}
			paths, _ := filepath.Glob(filepath.Join(dir, ".pigo/sessions/*.jsonl"))
			s, err := session.Open(paths[0], dir, "m")
			if err != nil {
				t.Fatal(err)
			}
			if len(s.Load()) != 1 || s.LatestCompaction() != nil {
				t.Fatal("commands entered history")
			}
			s.Close()
		}
	}
}

func TestCLICompactionConfigAndSinglePrompt(t *testing.T) {
	for _, mode := range []string{"auto prompt", "disabled prompt", "manual disabled", "high trigger", "small target", "defaults"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			size := 18000
			if mode == "defaults" {
				size = 400000
			}
			path, history := seedCompactSession(t, dir, size)
			var summaries, turns atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req deepseek.Request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				if req.Model != "fixture-model" {
					t.Error("resumed model not propagated", req.Model)
				}
				if len(req.Tools) == 0 {
					summaries.Add(1)
					if len(req.Messages) != 2 || req.Messages[0].Role != "system" {
						t.Error("invalid summary request")
					}
					summaryStop(w)
					return
				}
				turns.Add(1)
				if !reflect.DeepEqual(req.Messages[0], history[0]) {
					t.Error("system snapshot changed")
				}
				if mode == "auto prompt" || mode == "defaults" {
					if !strings.Contains(req.Messages[1].Content, privateSummary) {
						t.Error("normal request did not use checkpoint")
					}
				}
				stop(w)
			}))
			defer srv.Close()
			args := compactArgs(dir, path)
			input := ""
			switch mode {
			case "manual disabled":
				args = append(args, "-auto-compact=false")
				input = "/compact\n/compact\n/exit\n"
			case "disabled prompt":
				args = append(args, "-auto-compact=false", "-prompt", "next")
			case "high trigger":
				args = append(args, "-compact-trigger", "100000", "-prompt", "next")
			case "small target":
				args = append(args, "-compact-target", "1", "-prompt", "next")
			case "defaults":
				args = []string{"-workdir", dir, "-session", path, "-prompt", "next"}
			default:
				args = append(args, "-prompt", "next")
			}
			var out, errout bytes.Buffer
			if code := run(args, strings.NewReader(input), &out, &errout, envFor(srv.URL), nil); code != 0 {
				t.Fatal(code, errout.String())
			}
			checkPrivateOutput(t, &out, &errout)
			s, err := session.Open(path, dir, "m")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			wantCheckpoint := mode == "auto prompt" || mode == "manual disabled" || mode == "defaults"
			if (s.LatestCompaction() != nil) != wantCheckpoint {
				t.Fatal("config/checkpoint mismatch", mode, errout.String())
			}
			if mode == "manual disabled" {
				if summaries.Load() != 1 || turns.Load() != 0 || !reflect.DeepEqual(s.Load(), history) ||
					!strings.Contains(errout.String(), "no-op") || strings.Contains(errout.String(), "Allow ") {
					t.Fatal("manual command changed history/authorization", errout.String())
				}
			} else if turns.Load() != 1 || len(s.Load()) != len(history)+2 {
				t.Fatal("single prompt did not complete exactly one turn")
			}
			if mode == "auto prompt" && summaries.Load() != 1 {
				t.Fatal("auto did not summarize exactly once", summaries.Load())
			}
			if (mode == "disabled prompt" || mode == "high trigger") && summaries.Load() != 0 {
				t.Fatal("automatic switch/trigger not propagated")
			}
			if wantCheckpoint {
				for _, text := range []string{"[compact begin]", "[compact success]", "bytes ", "covered messages 2", "additional model API costs"} {
					if !strings.Contains(errout.String(), text) {
						t.Fatal("missing status", text, errout.String())
					}
				}
			}
			if mode == "small target" && (summaries.Load() != 0 || !strings.Contains(errout.String(), "[compact failure]")) {
				t.Fatal("target not propagated", errout.String())
			}
		})
	}
}

func TestCLIManualSummaryFailureKeepsAuthorization(t *testing.T) {
	dir := t.TempDir()
	path, history := seedCompactSession(t, dir, 18000)
	var summaries, turns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req deepseek.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if len(req.Tools) == 0 {
			summaries.Add(1)
			// Stream private text but deliberately omit [DONE].
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\n", privateSummary)
		} else if turns.Add(1) == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"w\",\"type\":\"function\",\"function\":{\"name\":\"write\",\"arguments\":\"{\\\"path\\\":\\\"file\\\",\\\"content\\\":\\\"ok\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
		} else {
			if !strings.Contains(req.Messages[len(req.Messages)-1].Content, "denied") {
				t.Error("manual command changed tool authorization")
			}
			stop(w)
		}
	}))
	defer srv.Close()
	var out, errout bytes.Buffer
	args := append(compactArgs(dir, path), "-auto-compact=false")
	if code := run(args, strings.NewReader("/compact\ntask\nn\n/exit\n"), &out, &errout, envFor(srv.URL), nil); code != 0 {
		t.Fatal(code, errout.String())
	}
	checkPrivateOutput(t, &out, &errout)
	if summaries.Load() != 1 || turns.Load() != 2 || !strings.Contains(errout.String(), "[compact failure]") ||
		!strings.Contains(errout.String(), "Compaction stopped: summary failed") || !strings.Contains(errout.String(), "Allow write") {
		t.Fatal("failure did not allow subsequent authorized input", errout.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "file")); !os.IsNotExist(err) {
		t.Fatal("denied tool executed", err)
	}
	s, err := session.Open(path, dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.LatestCompaction() != nil || !reflect.DeepEqual(s.Load()[:len(history)], history) || s.Load()[len(history)].Content != "task" {
		t.Fatal("failed command polluted history")
	}
}

func TestCLIAutoSummaryHTTPFailure(t *testing.T) {
	for _, hardLimit := range []bool{false, true} {
		t.Run(fmt.Sprint(hardLimit), func(t *testing.T) {
			dir := t.TempDir()
			size := 18000
			if hardLimit {
				size = 600000
			}
			path, history := seedCompactSession(t, dir, size)
			var summaries, turns atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req deepseek.Request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if len(req.Tools) == 0 {
					summaries.Add(1)
					w.WriteHeader(http.StatusInternalServerError)
					fmt.Fprint(w, privateSummary)
				} else {
					turns.Add(1)
					if !reflect.DeepEqual(req.Messages[:len(history)], history) {
						t.Error("fallback did not preserve original view")
					}
					stop(w)
				}
			}))
			defer srv.Close()
			var out, errout bytes.Buffer
			code := run(append(compactArgs(dir, path), "-prompt", "next"),
				strings.NewReader(""), &out, &errout, envFor(srv.URL), nil)
			checkPrivateOutput(t, &out, &errout)
			wantCode, wantTurns := 0, int32(1)
			if hardLimit {
				wantCode, wantTurns = 1, 0
			}
			if code != wantCode || turns.Load() != wantTurns || summaries.Load() != 1 ||
				!strings.Contains(errout.String(), "[compact failure]") {
				t.Fatal(code, turns.Load(), summaries.Load(), errout.String())
			}
			s, err := session.Open(path, dir, "m")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if s.LatestCompaction() != nil || len(s.Load()) != len(history)+int(wantTurns)*2 {
				t.Fatal("summary HTTP failure modified checkpoint/history")
			}
		})
	}
}

func TestCLICompactionSignals(t *testing.T) {
	for _, mode := range []string{"manual interrupt", "manual term", "auto interrupt"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path, history := seedCompactSession(t, dir, 18000)
			started := make(chan struct{}, 1)
			var summaries, turns atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req deepseek.Request
				json.NewDecoder(r.Body).Decode(&req)
				if len(req.Tools) == 0 {
					summaries.Add(1)
					started <- struct{}{}
					select {
					case <-r.Context().Done():
					case <-time.After(time.Second):
					}
				} else {
					turns.Add(1)
					stop(w)
				}
			}))
			defer srv.Close()
			signals := make(chan os.Signal, 1)
			go func() {
				<-started
				if mode == "manual term" {
					signals <- syscall.SIGTERM
				} else {
					signals <- os.Interrupt
				}
			}()
			args := compactArgs(dir, path)
			input := "/compact\nnext\n/exit\n"
			if mode == "auto interrupt" {
				args = append(args, "-prompt", "next")
			} else {
				args = append(args, "-auto-compact=false")
			}
			var out, errout bytes.Buffer
			code := run(args, strings.NewReader(input), &out, &errout, envFor(srv.URL), signals)
			wantCode, wantTurns := 0, int32(0)
			if mode == "auto interrupt" {
				wantCode = 1
			} else if mode == "manual interrupt" {
				wantTurns = 1
			}
			if code != wantCode || turns.Load() != wantTurns || summaries.Load() != 1 ||
				!strings.Contains(errout.String(), "[compact failure]") || !strings.Contains(errout.String(), "canceled") {
				t.Fatal(code, turns.Load(), errout.String())
			}
			s, err := session.Open(path, dir, "m")
			if err != nil {
				t.Fatal("lock leaked", err)
			}
			defer s.Close()
			if s.LatestCompaction() != nil || len(s.Load()) != len(history)+int(wantTurns)*2 {
				t.Fatal("cancellation changed checkpoint/history")
			}
		})
	}
}

func TestSignalStateActiveAndIdle(t *testing.T) {
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		root, cancel := context.WithCancel(context.Background())
		state := &signalState{rootCancel: cancel}
		active, end := state.begin(root)
		state.handle(sig)
		if active.Err() == nil || (root.Err() != nil) != (sig == syscall.SIGTERM) {
			t.Fatal("incorrect active signal semantics", sig)
		}
		end()
		state.handle(os.Interrupt)
		if root.Err() == nil {
			t.Fatal("idle interrupt did not exit")
		}
		cancel()
	}
}

// Isolate RLIMIT_FSIZE and SIGXFSZ from the test runner. The actual session file
// remains readable, but the next append fails at the current file size.
func TestCLIPersistenceFailure(t *testing.T) {
	mode := os.Getenv("PIGO_TEST_DISKFAIL")
	if mode == "" {
		for _, mode := range []string{"manual", "auto", "turn"} {
			t.Run(mode, func(t *testing.T) {
				cmd := exec.Command(os.Args[0], "-test.run=^TestCLIPersistenceFailure$", "-test.count=1")
				cmd.Env = append(os.Environ(), "PIGO_TEST_DISKFAIL="+mode)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("disk failure subprocess: %v\n%s", err, output)
				}
			})
		}
		return
	}
	dir := t.TempDir()
	path, history := seedCompactSession(t, dir, 18000)
	var originalLimit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &originalLimit); err != nil {
		t.Fatal(err)
	}
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)
	defer syscall.Setrlimit(syscall.RLIMIT_FSIZE, &originalLimit)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req deepseek.Request
		json.NewDecoder(r.Body).Decode(&req)
		calls.Add(1)
		st, err := os.Stat(path)
		if err != nil {
			t.Error(err)
			return
		}
		var limit syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
			t.Error(err)
			return
		}
		limit.Cur = uint64(st.Size())
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
			t.Error(err)
			return
		}
		if len(req.Tools) == 0 {
			summaryStop(w)
		} else {
			stop(w)
		}
	}))
	defer srv.Close()
	args := compactArgs(dir, path)
	input := "next\nmust not run\n/exit\n"
	if mode == "manual" {
		args = append(args, "-auto-compact=false")
		input = "/compact\nmust not run\n/exit\n"
	} else if mode == "turn" {
		args = append(args, "-auto-compact=false")
	}
	var out, errout bytes.Buffer
	if code := run(args, strings.NewReader(input), &out, &errout, envFor(srv.URL), nil); code != 1 ||
		calls.Load() != 1 || !strings.Contains(errout.String(), "session persistence failed") {
		t.Fatal(code, calls.Load(), errout.String())
	}
	checkPrivateOutput(t, &out, &errout)
	s, err := session.Open(path, dir, "m")
	if err != nil {
		t.Fatal("lock leaked or session damaged", err)
	}
	defer s.Close()
	wantMessages := len(history)
	if mode == "turn" {
		wantMessages++
	}
	if s.LatestCompaction() != nil || len(s.Load()) != wantMessages {
		t.Fatal("disk failure changed checkpoint or allowed subsequent input")
	}
}
