package tools

import (
	"context"
	"errors"
	"os"
	"strings"
	"syscall"
	"time"
)

// outcomeUnknownMarker opens every note the harness writes for a call that
// started but whose result it does not know: a command or subagent the turn's
// end cut off, or a call a crash left without a recorded result. The notes say
// only that. A plain failure ("signal: killed", "context canceled") reads as
// "nothing happened", and the model then repeats an action that did.
const outcomeUnknownMarker = "[outcome unknown: "

// OutcomeUnknown reports whether a tool result ends with such a note. The
// harness always makes one the last line, so output that only contains one (a
// printed log or transcript) does not count.
func OutcomeUnknown(result string) bool {
	last := result[strings.LastIndexByte(result, '\n')+1:]
	return strings.HasPrefix(last, outcomeUnknownMarker) && strings.HasSuffix(last, "]")
}

// stopCause says why ctx ended a call: its deadline, or the turn being stopped
// (by the user, a /stop, or the host).
func stopCause(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "the time limit ended"
	}
	return "the turn was stopped"
}

// stoppedCommandNote is the bash result's closing line when ctx ended before
// the command did. Only the shell itself is killed, so processes it started
// can outlive it.
func stoppedCommandNote(ctx context.Context) string {
	return outcomeUnknownMarker + stopCause(ctx) + " before this command finished. It may already have taken effect, and processes it started may still be running. Check the current state before you run it again.]"
}

// stoppedSubagentNote is the result of a subagent that can change things (it
// has bash or a file-writing tool) when ctx ended before its digest.
func stoppedSubagentNote(ctx context.Context, name string) string {
	return outcomeUnknownMarker + stopCause(ctx) + " before " + name + " reported back. Its edits and commands may already have taken effect. Check the current state before you call it again.]"
}

// TurnEndedResult is the result given to a call that a finished turn left
// unanswered: the model asked for a tool in a round that offered none, so the
// loop never ran it.
const TurnEndedResult = "Error: not run: the turn ended without running this call"

// UnrecordedResultNote is the result given to a call whose own result never
// reached the transcript, because Cortex exited while the call was pending.
func UnrecordedResultNote(tool string) string {
	note := outcomeUnknownMarker + "Cortex exited before it recorded a result for this call. "
	if readsOnly(tool) {
		return note + "The call only reads, so it is safe to make again.]"
	}
	return note + "It may not have started, may have taken effect, or may still be running. Check the current state before you make it again.]"
}

// readsOnly reports whether a tool changes nothing outside its own result.
// Anything not listed counts as able to change something: study is left out
// because its config can grant it bash and the file-writing tools.
func readsOnly(tool string) bool {
	switch tool {
	case FunctionReadFile, FunctionOutline, FunctionGrep,
		FunctionMemoryRead, FunctionMemorySearch, FunctionRecall,
		FunctionFetchURL, FunctionWebSearch, FunctionScanLandscape:
		return true
	}
	return false
}

// changesThings reports whether any of a subagent's tools can change something.
// Unlike Mutates, which gates file and shell access, it counts memory writes.
func changesThings(ts []Tool) bool {
	for _, t := range ts {
		if !readsOnly(t.Function.Name) {
			return true
		}
	}
	return false
}

// interruptGrace is how long cutOff waits for ctx to end after the shell died of
// an interrupt.
const interruptGrace = 100 * time.Millisecond

// cutOff reports whether the turn's end is what ended the shell. Call it right
// after the command returns: ctx may end later for a shell that was already
// done. killed says that ctx's end made exec kill the shell. A shell that
// exited by itself has a real exit code (0 or more) even then.
//
// A Ctrl-C that reaches the whole foreground process group (headless runs) can
// end the shell before the signal handler ends ctx, so a shell that died of an
// interrupt gets a moment for ctx to follow.
//
// Windows reports a killed process as exit code 1, so it is not detected there
// (the bash tool on Windows is #288).
func cutOff(ctx context.Context, state *os.ProcessState, killed bool) bool {
	if state == nil || state.ExitCode() >= 0 {
		return false
	}
	if killed {
		return true
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGINT {
		return false
	}
	select {
	case <-ctx.Done():
		return true
	case <-time.After(interruptGrace):
		return false
	}
}
