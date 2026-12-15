//go:build measure

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pigo/internal/deepseek"
	"pigo/internal/tools"
)

// Replay real read envelopes, never sending the source text to a model.
func TestMeasureSource(t *testing.T) {
	r, err := tools.New("../..", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	var reads []deepseek.Message
	for _, pattern := range []string{"cmd/pigo/*.go", "internal/*/*.go"} {
		paths, err := filepath.Glob(filepath.Join(r.Workdir, pattern))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range paths {
			if strings.HasSuffix(p, "_test.go") {
				continue
			}
			rel, err := filepath.Rel(r.Workdir, p)
			if err != nil {
				t.Fatal(err)
			}
			args, _ := json.Marshal(map[string]string{"path": rel})
			c := call(fmt.Sprint(len(files)), "read", string(args))
			v := r.Execute(t.Context(), c)
			var body struct {
				Content   string
				Truncated bool
			}
			if json.Unmarshal([]byte(v), &body) != nil || body.Truncated || body.Content == "" {
				t.Fatalf("expected complete read: %s", rel)
			}
			files = append(files, string(args))
			reads = append(reads, deepseek.Message{Role: "tool", ToolCallID: c.ID, Content: v})
		}
	}
	if len(files) < 8 {
		t.Fatal("insufficient source corpus")
	}
	size := func(m []deepseek.Message) int {
		if _, _, err := safeCuts(m); err != nil {
			t.Fatal(err)
		}
		b, err := serializedBudget(m, nil)
		if err != nil {
			t.Fatal(err)
		}
		return b.MessagesBytes
	}
	a := Agent{Compaction: DefaultCompactionOptions()}
	for seed := 1; seed <= 30; seed++ {
		order := rand.New(rand.NewSource(int64(seed))).Perm(len(files))
		m := []deepseek.Message{{Role: "system", Content: "system"}, {Role: "user", Content: "inspect"}}
		var rawTotal, budgetTotal, microTotal int
		for i, idx := range order {
			v := reads[idx]
			m = append(m, requests(call(v.ToolCallID, "read", files[idx])).Message, v)
			raw := size(m)
			a.Compaction.Auto = false
			budget := size(a.requestView(m, nil, nil))
			a.Compaction.Auto = true
			view := a.requestView(m, nil, nil)
			micro := size(view)
			if view[len(view)-1].Content != v.Content || m[len(m)-1].Content != v.Content {
				t.Fatal("latest read changed")
			}
			rawTotal += raw
			budgetTotal += budget
			microTotal += micro
			if i+1 == 4 || i+1 == len(files) {
				t.Logf("DATA source,%d,%d,%d,%d,%d,%d,%d,%d", seed, i+1, raw, budget, micro, rawTotal, budgetTotal, microTotal)
			}
		}
	}
}

// Exercise the real HTTP/SSE client, preflight, workflow, JSONL and retry.
// The replacement call is scripted, not an evaluation of model intelligence.
func TestMeasureRecovery(t *testing.T) {
	for round := 1; round <= 30; round++ {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			status := []int{429, 503}[round%2]
			var requestsSeen atomic.Int32
			a := testAgent(t, nil)
			path := filepath.Join(a.Tools.Workdir, "out")
			var writeEvents int
			a.ToolEvent = func(c deepseek.ToolCall, result string) {
				if c.Function.Name == "write" && result == "" {
					writeEvents++
				}
			}
			a.Tools.Authorize = func(context.Context, deepseek.ToolCall) bool { return true }
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req deepseek.Request
				if json.NewDecoder(r.Body).Decode(&req) != nil {
					t.Error("bad request")
					w.WriteHeader(400)
					return
				}
				var results []deepseek.Message
				for _, m := range req.Messages {
					if m.Role == "tool" {
						results = append(results, m)
					}
				}
				n := requestsSeen.Add(1)
				write := call("w", "write", `{"path":"out","content":"ok"}`)
				var calls []deepseek.ToolCall
				switch n {
				case 1:
					calls = []deepseek.ToolCall{write, call("bad", "read", `{"offset":1}`)}
				case 2:
					if _, err := os.Stat(path); !os.IsNotExist(err) || len(results) != 2 {
						t.Error("invalid batch side effect or feedback")
						w.WriteHeader(400)
						return
					}
					for i, code := range []string{"batch_rejected", "invalid_call"} {
						if results[i].ToolCallID != []string{"w", "bad"}[i] || !strings.Contains(results[i].Content, code) || !strings.Contains(results[i].Content, `"executed":false`) {
							t.Error("invalid preflight feedback")
						}
					}
					write.ID = "corrected"
					calls = []deepseek.ToolCall{write, call("read", "read", `{"path":"out"}`)}
				case 3, 4:
					if len(results) != 4 || results[2].ToolCallID != "corrected" || results[3].ToolCallID != "read" || !strings.Contains(results[2].Content, `"written":2`) || !strings.Contains(results[3].Content, `"content":"ok"`) {
						t.Error("missing previous results")
					}
					if n == 3 {
						w.WriteHeader(status)
						return
					}
				default:
					t.Errorf("unexpected request %d", n)
					w.WriteHeader(400)
					return
				}
				finish, delta := "stop", map[string]any{"content": "done"}
				if len(calls) > 0 {
					var chunks []map[string]any
					for i, c := range calls {
						chunks = append(chunks, map[string]any{"index": i, "id": c.ID, "type": c.Type, "function": c.Function})
					}
					finish, delta = "tool_calls", map[string]any{"tool_calls": chunks}
				}
				data, _ := json.Marshal(delta)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", data, finish)
			}))
			defer server.Close()
			client, err := deepseek.NewClient(server.URL, "fake", "fake", 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			a.Model = client
			a.Thinking = "disabled"
			if err := a.RunTurn(t.Context(), "write and check"); err != nil {
				t.Fatal(err)
			}
			if requestsSeen.Load() != 4 || writeEvents != 1 || len(a.Store.Pending()) != 0 {
				t.Fatal(requestsSeen.Load(), writeEvents)
			}
			t.Logf("DATA recovery,%d,%d,%d,%d", round, status, requestsSeen.Load(), writeEvents)
		})
	}
}

// Stress the real dispatcher separately from timing: one failed worker and
// seven large reports with non-ASCII and escapable characters.
func TestMeasureReports(t *testing.T) {
	r, err := tools.New(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	var specs []tools.AgentSpec
	for i := range 8 {
		name := fmt.Sprintf("job%d", i)
		specs = append(specs, tools.AgentSpec{Name: name, Role: tools.RoleExplore, Prompt: name})
	}
	args, err := json.Marshal(tools.DelegateArguments{Task: "reports", Agents: specs})
	if err != nil {
		t.Fatal(err)
	}
	for round := 1; round <= 30; round++ {
		bad := (round - 1) % len(specs)
		text := strings.Repeat("报告\n\"", 4096+round)
		model := script(func(m []deepseek.Message, _ bool) (deepseek.Response, error) {
			if m[1].Content == specs[bad].Name {
				return deepseek.Response{}, errors.New("scripted failure")
			}
			return done(m[1].Content + text), nil
		})
		d := Dispatcher{Parent: r, MaxSteps: 1, MaxParallel: 8, Model: model, Thinking: "disabled"}
		raw := d.Dispatch(t.Context(), string(args))
		var v delegateResult
		if len(raw) > 96<<10 || json.Unmarshal([]byte(raw), &v) != nil || len(v.Results) != 8 || !v.Truncated {
			t.Fatalf("unexpected report size=%d", len(raw))
		}
		for i, res := range v.Results {
			if res.Name != specs[i].Name {
				t.Fatal("wrong order")
			}
			if i == bad {
				if res.Status != "failed" || res.Error != "model_failed" {
					t.Fatal("wrong failure")
				}
			} else if res.Status != "completed" || !strings.HasPrefix(res.Content, res.Name) || !strings.HasPrefix(res.Name+text, res.Content) {
				t.Fatal("lost sibling report")
			}
		}
		t.Logf("DATA reports,%d,%d,%d", round, bad, len(raw))
	}
}

// Two model steps per child separated by a real file read. Scripted waits
// model independent I/O, not provider throughput, network or inference time.
func TestMeasureDispatch(t *testing.T) {
	r, err := tools.New(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	var specs []tools.AgentSpec
	for i := range 8 {
		name := fmt.Sprintf("file%d", i)
		if err := os.WriteFile(filepath.Join(r.Workdir, name), []byte("result-"+name), 0600); err != nil {
			t.Fatal(err)
		}
		specs = append(specs, tools.AgentSpec{Name: name, Role: tools.RoleExplore, Prompt: name})
	}
	encode := func(specs []tools.AgentSpec) string {
		b, err := json.Marshal(tools.DelegateArguments{Task: "inspect", Agents: specs})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, n := range []int{4, 8} {
		for _, delay := range []int{0, 20} {
			model := script(func(m []deepseek.Message, summary bool) (deepseek.Response, error) {
				if summary || len(m) < 2 {
					return deepseek.Response{}, errors.New("unexpected model input")
				}
				time.Sleep(time.Duration(delay) * time.Millisecond)
				if len(m) == 2 {
					return requests(call("read", "read", fmt.Sprintf(`{"path":%q}`, m[1].Content))), nil
				}
				var result struct{ Content string }
				for _, v := range m {
					if v.Role == "tool" && json.Unmarshal([]byte(v.Content), &result) == nil && result.Content == "result-"+m[1].Content {
						return done(result.Content), nil
					}
				}
				return deepseek.Response{}, errors.New("wrong file read")
			})
			d := Dispatcher{Parent: r, MaxSteps: 2, MaxParallel: n, Model: model, Thinking: "disabled"}
			var serial []string
			for i := range n {
				serial = append(serial, encode(specs[i:i+1]))
			}
			parallel := []string{encode(specs[:n])}
			run := func(inputs []string) int64 {
				reports := make([]string, len(inputs))
				start := time.Now()
				for i, in := range inputs {
					reports[i] = d.Dispatch(t.Context(), in)
				}
				elapsed := time.Since(start).Nanoseconds()
				idx := 0
				for _, report := range reports {
					var v delegateResult
					if json.Unmarshal([]byte(report), &v) != nil || len(report) > tools.MaxSubagentTotalResult || v.Truncated {
						t.Fatal(report)
					}
					for _, res := range v.Results {
						if idx >= n || res.Name != specs[idx].Name || res.Status != "completed" || res.Content != "result-"+res.Name {
							t.Fatal(report)
						}
						idx++
					}
				}
				if idx != n {
					t.Fatal("missing results", idx, reports)
				}
				return elapsed
			}
			run(serial)
			run(parallel)
			for round := 1; round <= 30; round++ {
				var s, p int64
				if round%2 == 1 {
					s = run(serial)
					p = run(parallel)
				} else {
					p = run(parallel)
					s = run(serial)
				}
				t.Logf("DATA dispatch,%d,%d,%d,%d,%d", round, n, delay, s, p)
			}
		}
	}
}
