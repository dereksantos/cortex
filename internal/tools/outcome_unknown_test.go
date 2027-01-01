package tools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	agent "github.com/dereksantos/cortex/internal/agent"
)

// endableCtx is a context a test ends by hand with the error it chooses, so a
// deadline can "pass" exactly when the command is known to be running.
type endableCtx struct {
	context.Context
	done chan struct{}
	err  error
}

func (c endableCtx) Done() <-chan struct{} { return c.done }

func (c endableCtx) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// TestBashCutOffReportsUnknownOutcome runs a real command, ends ctx once the
// command has taken effect, and reads what the model is told.
func TestBashCutOffReportsUnknownOutcome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a killed process has no signal status on Windows; the bash tool there is #288 phase 3")
	}
	cases := []struct {
		name string
		err  error
		want string
	}{
		{name: "turn stopped", err: context.Canceled, want: "the turn was stopped before this command finished"},
		{name: "deadline passed", err: context.DeadlineExceeded, want: "the time limit ended before this command finished"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			effect := filepath.Join(t.TempDir(), "effect")
			ctx := endableCtx{Context: context.Background(), done: make(chan struct{}), err: tc.err}
			go func() {
				defer close(ctx.done)
				for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
					if _, err := os.Stat(effect); err == nil {
						return
					}
				}
			}()
			// exec: the shell becomes sleep, so the kill ends it at once.
			out, outcome, err := Execute(ctx, bashCall(t, "echo partial; touch '"+effect+"'; exec sleep 60"), refuserGate{gateOk: true})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if _, err := os.Stat(effect); err != nil {
				t.Fatalf("the command never took effect, so this proves nothing: %v", err)
			}
			for _, want := range []string{"partial", tc.want, "may already have taken effect", "Check the current state before you run it again"} {
				if !strings.Contains(out, want) {
					t.Errorf("result = %q, want it to contain %q", out, want)
				}
			}
			if strings.Contains(out, "[exit error:") {
				t.Errorf("result = %q, must not also read as a plain failure", out)
			}
			if !OutcomeUnknown(out) {
				t.Errorf("OutcomeUnknown(%q) = false, want true", out)
			}
			if !outcome.Ran || outcome.ExitCode == 0 {
				t.Errorf("outcome = %+v, want a run that is not a pass", outcome)
			}
		})
	}
}

// TestBashNotStartedSaysNotRun: when the turn is over before the spawn, the
// harness does know the outcome, and says so.
func TestBashNotStartedSaysNotRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	effect := filepath.Join(t.TempDir(), "effect")
	out, outcome, err := Execute(ctx, bashCall(t, "touch '"+effect+"'"), refuserGate{gateOk: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if _, err := os.Stat(effect); !os.IsNotExist(err) {
		t.Fatalf("stat effect = %v, want it absent: the command ran", err)
	}
	if !strings.Contains(out, "not run") || OutcomeUnknown(out) {
		t.Errorf("result = %q, want a plain not-run statement", out)
	}
	if outcome.Ran {
		t.Errorf("outcome = %+v, want Ran=false", outcome)
	}
}

// TestKnownOutcomesStayKnown: an exit the harness observed is reported as
// that, never as unknown.
func TestKnownOutcomesStayKnown(t *testing.T) {
	out, _, err := Execute(context.Background(), bashCall(t, "exit 3"), refuserGate{gateOk: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "[exit error: exit status 3]") || OutcomeUnknown(out) {
		t.Errorf("result = %q, want the real exit status", out)
	}

	// The shell exited by itself and the turn was stopped just after.
	cmd := exec.Command("bash", "-c", "exit 3")
	var exitErr *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exitErr) {
		t.Fatalf("run: %v, want an exit error", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if cutOff(ctx, cmd.ProcessState) {
		t.Error("cutOff = true for a shell that exited with its own code")
	}
}

// stoppedSubagent ends ctx while the subagent runs, as a stopped turn does.
type stoppedSubagent struct {
	headlessDeps
	cancel context.CancelFunc
}

func (stoppedSubagent) Outline(string, int) (string, error) { return "OUTLINE", nil }

func (d stoppedSubagent) RunSubagent(ctx context.Context, _ Subagent, _ string) (string, error) {
	d.cancel()
	return "", ctx.Err()
}

func TestStoppedSubagent(t *testing.T) {
	cases := []struct {
		tool        string
		wantUnknown bool
	}{
		{tool: FunctionAgent, wantUnknown: true},  // has bash and the editing tools
		{tool: FunctionStudy, wantUnknown: false}, // only reads: nothing to check
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			call := agent.ToolCall{Function: agent.FunctionCall{Name: tc.tool, Arguments: `{"path":".","goal":"g"}`}}
			out, _, err := Execute(ctx, call, stoppedSubagent{cancel: cancel})
			if got := OutcomeUnknown(out); got != tc.wantUnknown {
				t.Errorf("OutcomeUnknown(%q) = %v, want %v", out, got, tc.wantUnknown)
			}
			if gotErr := err != nil; gotErr == tc.wantUnknown {
				t.Errorf("err = %v, want an error only when the outcome is not in doubt", err)
			}
		})
	}
}

func TestUnrecordedResultNote(t *testing.T) {
	cases := []struct {
		tool, want string
	}{
		{FunctionBash, "Check the current state before you make it again"},
		{FunctionWriteFile, "Check the current state before you make it again"},
		{FunctionAgent, "Check the current state before you make it again"},
		{"a_tool_added_later", "Check the current state before you make it again"},
		{FunctionReadFile, "safe to make again"},
		{FunctionStudy, "safe to make again"},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			got := UnrecordedResultNote(tc.tool)
			if !OutcomeUnknown(got) || !strings.Contains(got, tc.want) {
				t.Errorf("UnrecordedResultNote(%q) = %q, want an unknown outcome and %q", tc.tool, got, tc.want)
			}
		})
	}
}
