package tools

import (
	"context"
	"errors"
	"os"
	"strings"
)

// outcomeUnknownMarker opens every note the harness writes for a call that
// started but whose result it does not know: a command or subagent the turn's
// end cut off, or a call a crash left without a recorded result. The notes say
// only that. A plain failure ("signal: killed", "context canceled") reads as
// "nothing happened", and the model then repeats an action that did.
const outcomeUnknownMarker = "[outcome unknown: "

// OutcomeUnknown reports whether a tool result carries such a note. The harness
// always starts one on a new line.
func OutcomeUnknown(result string) bool {
	return strings.HasPrefix(result, outcomeUnknownMarker) || strings.Contains(result, "\n"+outcomeUnknownMarker)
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
// Anything not listed counts as able to change something.
func readsOnly(tool string) bool {
	switch tool {
	case FunctionReadFile, FunctionOutline, FunctionGrep, FunctionStudy,
		FunctionMemoryRead, FunctionMemorySearch, FunctionRecall,
		FunctionFetchURL, FunctionWebSearch, FunctionScanLandscape:
		return true
	}
	return false
}

// changesThings reports whether any of a subagent's tools can change something.
func changesThings(ts []Tool) bool {
	for _, t := range ts {
		if !readsOnly(t.Function.Name) {
			return true
		}
	}
	return false
}

// cutOff reports whether the end of ctx killed the shell. A shell that exited
// by itself has a real exit code (0 or more) even if ctx ended meanwhile.
// Windows reports a killed process as exit code 1, so it is not detected there
// (the bash tool on Windows is #288).
func cutOff(ctx context.Context, state *os.ProcessState) bool {
	return ctx.Err() != nil && state != nil && state.ExitCode() < 0
}
