package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dereksantos/cortex/internal/cache"
	"github.com/dereksantos/cortex/internal/shellrisk"
	"github.com/dereksantos/cortex/internal/tools"
)

// scriptedBackend answers with the scripted SSE bodies in order (then "done"), and
// keeps every request's messages: what the model was really sent.
type scriptedBackend struct {
	*httptest.Server
	mu   sync.Mutex
	sent [][]sentMsg
}

type sentMsg struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []ToolCall      `json:"tool_calls"`
}

func newScriptedBackend(t *testing.T, bodies ...string) *scriptedBackend {
	t.Helper()
	b := &scriptedBackend{}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		var req struct {
			Messages []sentMsg `json:"messages"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		b.sent = append(b.sent, req.Messages)
		body := sseBody(
			`{"choices":[{"delta":{"role":"assistant","content":"done"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
		)
		if n := len(b.sent); n <= len(bodies) {
			body = bodies[n-1]
		}
		io.WriteString(w, body)
	}))
	t.Cleanup(b.Close)
	return b
}

// lastRequest returns the last request's tool results by call id, and fails on
// a call with no result or more than one (a strict backend rejects both).
func (b *scriptedBackend) lastRequest(t *testing.T) map[string]string {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.sent) == 0 {
		t.Fatal("no request reached the backend")
	}
	msgs := b.sent[len(b.sent)-1]
	results := map[string]string{}
	for _, m := range msgs {
		if m.Role != RoleTool {
			continue
		}
		if _, dup := results[m.ToolCallID]; dup {
			t.Errorf("call %q has more than one result on the wire", m.ToolCallID)
		}
		results[m.ToolCallID] = string(m.Content)
	}
	for _, m := range msgs {
		for _, c := range m.ToolCalls {
			if _, ok := results[c.ID]; !ok {
				t.Errorf("call %q has no result on the wire", c.ID)
			}
		}
	}
	return results
}

func allowAllShell(context.Context, string, string) (shellrisk.Level, string, error) {
	return shellrisk.Safe, "test: safe", nil
}

// TestStoppedCommandNextTurn stops a turn while its command runs, then checks
// what the model is sent at the start of the next turn.
func TestStoppedCommandNextTurn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a killed process has no signal status on Windows; the bash tool there is #288 phase 3")
	}
	quickRetries(t)
	root := t.TempDir()
	t.Chdir(root)
	args, err := json.Marshal(map[string]string{"command": "touch effect; exec sleep 60"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	call, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{
		"role": "assistant",
		"tool_calls": []any{map[string]any{"index": 0, "id": "c1", "type": "function",
			"function": map[string]any{"name": FunctionBash, "arguments": string(args)}}},
	}}}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	srv := newScriptedBackend(t, sseBody(string(call),
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))

	cs := &CortexSession{classifyShell: allowAllShell, Request: &AgentRequest{Model: "m", BaseURL: srv.URL,
		Messages: []Message{{Role: RoleSystem, Content: "s"}}}}
	cs.StartTranscript()
	t.Cleanup(func() { cs.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer cancel()
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if _, err := os.Stat(filepath.Join(root, "effect")); err == nil {
				return
			}
		}
	}()
	res, err := cs.Turn(ctx, "deploy it")
	if err == nil || !res.Interrupted {
		t.Fatalf("Turn = %+v, %v; want an interrupted turn", res, err)
	}
	if _, err := cs.Turn(context.Background(), "go on"); err != nil {
		t.Fatalf("next turn: %v", err)
	}
	got := srv.lastRequest(t)["c1"]
	if !strings.Contains(got, "outcome unknown") || !strings.Contains(got, "Check the current state before you run it again") {
		t.Errorf("the next turn told the model %q about the stopped command, want its outcome reported as unknown", got)
	}
}

// TestResumeReportsUnrecordedCalls resumes a transcript that a process left
// behind when it exited with calls pending.
func TestResumeReportsUnrecordedCalls(t *testing.T) {
	quickRetries(t)
	crashed := newTestSession(t)
	crashed.turnNo = 1
	crashed.Append(Message{Role: RoleUser, Content: "deploy it"})
	crashed.Append(Message{Role: "assistant", ToolCalls: []ToolCall{
		{ID: "c1", Type: "function", Function: FunctionCall{Name: FunctionBash, Arguments: `{"command":"./build"}`}},
		{ID: "c2", Type: "function", Function: FunctionCall{Name: FunctionBash, Arguments: `{"command":"./deploy"}`}},
		{ID: "c3", Type: "function", Function: FunctionCall{Name: FunctionReadFile, Arguments: `{"path":"log"}`}},
	}})
	crashed.Append(Message{Role: RoleTool, ToolCallID: "c1", Content: "built"})
	id := crashed.SessionID
	crashed.transcript.Close()

	srv := newScriptedBackend(t)
	for _, life := range []string{"first resume", "second resume"} {
		t.Run(life, func(t *testing.T) {
			cs := &CortexSession{Window: 100000, Request: &AgentRequest{Model: "m", BaseURL: srv.URL}}
			if err := cs.ResumeTranscript(id); err != nil {
				t.Fatalf("resume: %v", err)
			}
			defer cs.Close()
			if life == "first resume" && cs.turns != 1 {
				t.Errorf("turns = %d, want 1: the added results belong to the turn that was cut off", cs.turns)
			}
			if _, err := cs.Turn(context.Background(), "go on"); err != nil {
				t.Fatalf("Turn: %v", err)
			}
			got := srv.lastRequest(t)
			for call, want := range map[string]string{
				"c1": "built",
				"c2": "Check the current state before you make it again",
				"c3": "safe to make again",
			} {
				if !strings.Contains(got[call], want) {
					t.Errorf("result of %s = %q, want it to contain %q", call, got[call], want)
				}
			}
			if strings.Contains(got["c1"], "outcome unknown") {
				t.Errorf("result of c1 = %q: a recorded result must stay as it was", got["c1"])
			}
		})
	}
}

// TestUnrecordedResultsOnlyAtTheEnd: a batch the session already went past is
// left alone.
func TestUnrecordedResultsOnlyAtTheEnd(t *testing.T) {
	calls := Message{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Function: FunctionCall{Name: FunctionBash}}}}
	answer := Message{Role: RoleTool, ToolCallID: "c1", Content: "ok"}
	twice := Message{Role: "assistant", ToolCalls: append(calls.ToolCalls[:1:1], calls.ToolCalls[0])}
	user := Message{Role: RoleUser, Content: "go on"}
	cases := []struct {
		name string
		msgs []Message
		want int
	}{
		{"pending at the end", []Message{user, calls}, 1},
		{"answered", []Message{user, calls, answer}, 0},
		{"one ID for two calls, one answered", []Message{user, twice, answer}, 1},
		{"pending, then the session went on", []Message{user, calls, user}, 0},
		{"no calls", []Message{user}, 0},
		{"empty", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := unrecordedResults(tc.msgs, false); len(got) != tc.want {
				t.Errorf("unrecordedResults = %+v, want %d", got, tc.want)
			}
		})
	}
}

// TestResumeAfterTheTurnEnded: a wrap-up round offers no tools, so a call in its
// reply never ran. The turn still ended, and the model is told so.
func TestResumeAfterTheTurnEnded(t *testing.T) {
	quickRetries(t)
	cs := newTestSession(t)
	cs.ws = cs.newWorkingSet(len(cs.Request.Messages))
	cs.turnNo, cs.turns = 1, 1
	cs.Append(Message{Role: RoleUser, Content: "deploy it"})
	cs.Append(Message{Role: "assistant", Content: "Built. Next I would deploy.", ToolCalls: []ToolCall{
		{ID: "c1", Type: "function", Function: FunctionCall{Name: FunctionBash, Arguments: `{"command":"./deploy"}`}},
	}})
	cs.writeSessionState() // what Turn writes as it returns
	id := cs.SessionID
	cs.transcript.Close()

	srv := newScriptedBackend(t)
	resumed := &CortexSession{Window: 100000, Request: &AgentRequest{Model: "m", BaseURL: srv.URL}}
	if err := resumed.ResumeTranscript(id); err != nil {
		t.Fatalf("resume: %v", err)
	}
	defer resumed.Close()
	if _, err := resumed.Turn(context.Background(), "go on"); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	got := srv.lastRequest(t)["c1"]
	if !strings.Contains(got, "not run") || strings.Contains(got, "outcome unknown") {
		t.Errorf("result of c1 = %q, want a plain not-run statement", got)
	}
}

// TestInTurnStubKeepsUnknownOutcome: the one-line stub that replaces an older
// result during a long turn must not call an unknown outcome ok.
func TestInTurnStubKeepsUnknownOutcome(t *testing.T) {
	cs := indemoteSession(120000)
	turnStart := len(cs.Request.Messages)
	for i := 0; i < 30; i++ {
		a, r := indemoteToolResult(i, 12000)
		if i == 0 {
			r.Content += "\n" + tools.UnrecordedResultNote(FunctionBash)
		}
		cs.Request.Messages = append(cs.Request.Messages, a, r)
	}
	cs.applyInTurnDemotion(cs.Request, turnStart)
	first, second := cs.Request.Messages[turnStart+1].Content, cs.Request.Messages[turnStart+3].Content
	if !strings.HasPrefix(first, "[demoted:") || !strings.Contains(first, " lines, outcome unknown") {
		t.Errorf("stub of the cut-off call = %q, want its outcome unknown", first200(first))
	}
	if !strings.HasPrefix(second, "[demoted:") || !strings.Contains(second, " lines, ok") {
		t.Errorf("stub of a finished call = %q, want ok", first200(second))
	}
}

// TestOutlineKeepsUnknownOutcome: once the turn is demoted, its one-line
// outline must not turn an unknown outcome into a success.
func TestOutlineKeepsUnknownOutcome(t *testing.T) {
	msgs := []Message{
		{Role: RoleUser, Content: "deploy it"},
		{Role: "assistant", ToolCalls: []ToolCall{
			{ID: "c1", Function: FunctionCall{Name: FunctionBash, Arguments: `{"command":"./deploy"}`}},
			{ID: "c2", Function: FunctionCall{Name: FunctionBash, Arguments: `{"command":"ls"}`}},
		}},
	}
	msgs = append(msgs, unrecordedResults(msgs, false)[0], Message{Role: RoleTool, ToolCallID: "c2", Content: "a\nb"})
	entry := turnOutlineEntry(1, cache.TurnSpan{Start: 0, End: len(msgs)}, msgs, "s")
	if len(entry.Actions) != 2 {
		t.Fatalf("actions = %v, want 2", entry.Actions)
	}
	if !strings.HasSuffix(entry.Actions[0], "[outcome unknown]") {
		t.Errorf("stopped call outlines as %q, want [outcome unknown]", entry.Actions[0])
	}
	if !strings.HasSuffix(entry.Actions[1], "[ok]") {
		t.Errorf("finished call outlines as %q, want [ok]", entry.Actions[1])
	}
}
