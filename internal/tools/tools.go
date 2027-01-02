// Package tools holds the tool surface the loop exposes to the model: the
// tool declarations, the ToolCall dispatcher, and each tool's implementation.
//
// The tools are extracted from cmd/cortex/main.go as a pure move — no behavior
// change. The session coupling (study engine, shell-risk gate, delete
// confinement, retrieval) is exposed through the ToolDeps interface so the
// tools package doesn't import the session package (which would be a cycle,
// since session imports tools for the tool declarations).
package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/dereksantos/cortex/internal/agent"
	"github.com/dereksantos/cortex/internal/outline"
	"github.com/dereksantos/cortex/internal/shellrisk"
)

// The tool-call vocabulary lives in internal/agent (the leaf the engine and this
// package share); aliased here so the declarations and dispatch read unchanged.
// The dependency arrow is internal/tools → internal/agent.
type (
	Tool         = agent.Tool
	ToolFunction = agent.ToolFunction
	ToolCall     = agent.ToolCall
	FunctionCall = agent.FunctionCall
)

// The tool deps are segmented into narrow, consumer-owned role-interfaces
// (Interface Segregation): each tool depends only on the slice it uses, and the
// fat ToolDeps that Execute's switch consumes is assembled by EMBEDDING the
// parts — not hand-listed. *CortexSession satisfies every one of them
// structurally (asserted at the composition root in main.go).

// MemoryStore is the model-driven note surface (memory_* tools). See
// internal/memory and docs/memory-tools.md. Every method's scope is the
// optional tool-call arg ("project" default | "user",
// docs/cross-source-learning.md piece 1) — "" means the caller-specific
// default: MemoryWrite/MemoryForget default to "project" (never touch the
// wrong tier on an unset scope); MemoryRead shadows project-over-user;
// MemorySearch spans both, tier-tagging each hit.
type MemoryStore interface {
	// MemoryWrite creates or updates a named note and returns a confirmation
	// (the normalized name).
	MemoryWrite(name, content, scope string) (result string, err error)
	// MemoryRead returns one note's body in full.
	MemoryRead(name, scope string) (body string, err error)
	// MemorySearch returns notes matching the query as a formatted list (name —
	// hook — updated date), ready to hand back as the tool result.
	MemorySearch(query, scope string) (results string, err error)
	// MemoryForget removes a note and returns a confirmation.
	MemoryForget(name, scope string) (result string, err error)
}

// Recaller resolves an outline citation back to the raw transcript messages
// it stands for (docs/context-architecture.md: demotion is recoverable).
type Recaller interface {
	Recall(citation string) (string, error)
}

// Summarizer reduces a free-text file (no structural map) to a digest via
// sequential chunk-and-fold. Used by oversized shell-output study; permanent,
// unrelated to the study subagent. The compressed flag is unused there.
type Summarizer interface {
	// Summarize reduces a file to a digest toward goal.
	Summarize(ctx context.Context, path, goal string, window int) (digest string, compressed bool, err error)
	// SummarizeText reduces content (already in memory) to a digest toward goal.
	SummarizeText(ctx context.Context, content, goal string, window int) (digest string, compressed bool, err error)
}

// Outliner renders the structural map of a path (the study tool's seed + the
// outline tool). Satisfied by *CortexSession via internal/outline.
type Outliner interface {
	Outline(path string, budget int) (rendered string, err error)
}

// SeedBudgeter exposes the outline token budget runSubagent uses to seed a
// subagent profile (Study or Agent — the same budget is shared by both,
// hence one method rather than a per-profile one) before its loop starts.
// Config-overridable via subagents.seed_budget_tokens; StudySeedBudget
// remains the constant default for headlessDeps and any caller that never
// wires a config-bound override.
type SeedBudgeter interface {
	SeedBudget() int
}

// SubAgentRunner runs a Subagent profile on the shared engine. Satisfied by
// *CortexSession (RunSubagent). The study tool is the only caller today.
type SubAgentRunner interface {
	RunSubagent(ctx context.Context, sa Subagent, seed string) (digest string, err error)
}

// BashOutcome is the structured outcome of a bash tool call (issue #219):
// whether the command's process RAN, and, when it did, the exit code the
// process returned (0 when it exited 0; 1 for a signal-killed run — a
// signal has no exit status, and exec reports -1 for it, so bash maps it to
// a plain non-zero failure — the real exit code otherwise). It is a POSITIVE signal — Ran is set
// only on the path that spawned the process — so a consumer of the call's
// fate (the turn receipt's bash recorder, cmd/cortex) never infers "it ran
// and exited 0" from the absence of a marker in the result message: a call
// the tool disabled, a call a validation rejected, and a command the shell
// gate refused (or the user declined) all come back Ran=false, and the
// message is the reason, not a run.
type BashOutcome struct {
	Ran      bool
	ExitCode int
}

// ShellGate runs the shell-risk gate. Returns (message, ok); ok=false means
// the command must not run and message explains why. The structured fate of
// a bash call — ran or not, and its exit code — is the BashOutcome Execute
// returns, so the seam carries no outcome of its own.
type ShellGate interface {
	GateShell(ctx context.Context, command string) (string, bool)
}

// DeleteGate reports whether remove_path is enabled, and the workspace root it's
// confined to.
type DeleteGate interface {
	AllowDelete() (root string, allowed bool)
}

// ConfigProvider exposes tool enable/disable configuration.
// Tools can query this to check if they are enabled via config.
type ConfigProvider interface {
	IsToolEnabled(toolName string) bool
}

// Validator provides optional validation for tool calls beyond config enable/disable.
// If ValidateToolCall returns (false, msg), the tool call is rejected with msg as the observation.
// This is for dynamic validation (e.g., watermark deltas must be within bounds).
type Validator interface {
	ValidateToolCall(tc ToolCall) (bool, string)
}

// OutlineModifier provides methods to modify the outline.
// This is implemented by *CortexSession.
type OutlineModifier interface {
	RemoveOutlineEntry(citation string) bool
	// MergeOutlineEntries replaces the contiguous outline entries from
	// startCitation through endCitation with one merged entry and returns its
	// spanning citation (which recall resolves to all the original messages).
	MergeOutlineEntries(startCitation, endCitation string) (string, error)
	OutlineLen() int
}

// WatermarkAdjuster provides methods to adjust working set watermarks.
// This is implemented by *CortexSession.
type WatermarkAdjuster interface {
	AdjustWatermarks(highDelta, lowDelta int) (int, int, int, int, error)
}

// Quieter reports whether terminal emission is suppressed (headless `cortex
// turn`, serve, discord). It's cross-cutting infra rather than a domain
// capability, so printToolAction (and any narrow consumer like
// scanLandscape, which otherwise needs only MemoryStore) can depend on just
// this instead of the whole ToolDeps surface — same segregation this file
// applies to every other embedded piece of ToolDeps.
type Quieter interface {
	Quiet() bool
}

// AttributionProvider exposes the commit-attribution trailer for the bash
// tool's git-commit backstop (classifyAttribution). The provider
// resolves it fully itself (the code role's resolved model included) —
// AttributionCommit returns "" when attribution is disabled or no commit
// trailer is configured.
type AttributionProvider interface {
	// AttributionCommit returns the commit trailer to add to a git commit
	// (model already substituted), or "" for none.
	AttributionCommit() string
}

// ToolDeps is the union Execute's big switch consumes — assembled from the parts
// by embedding, not hand-listed. A pure tool (read_file body, edit_file, grep,
// outline) takes none of these; a memory tool depends only on MemoryStore; the
// study tool needs Outliner (to seed) + SubAgentRunner (to run). The implementors
// are concrete types that satisfy it structurally — *CortexSession (production,
// asserted at the composition root in main.go) and headlessDeps (the nil-safe stub
// below) — so the interface is never constructed; the concretes are.
type ToolDeps interface {
	MemoryStore
	Summarizer
	Outliner
	SeedBudgeter
	SubAgentRunner
	ShellGate
	DeleteGate
	Quieter
	// Recaller resolves an outline citation back to the raw transcript messages
	// it stands for (docs/context-architecture.md: demotion is recoverable).
	Recaller
	// ConfigProvider exposes tool enable/disable configuration.
	ConfigProvider
	// Validator provides optional validation for tool calls beyond config.
	Validator
	// OutlineModifier provides methods to modify the outline.
	OutlineModifier
	// WatermarkAdjuster provides methods to adjust working set watermarks.
	WatermarkAdjuster
	// AttributionProvider exposes attribution configuration.
	AttributionProvider
}

// headlessDeps is the nil-safe ToolDeps substituted by Execute when a tool is
// dispatched without a session. It mirrors the old nil-*CortexSession path:
// the shell gate fails closed through shellrisk with no classifier and no
// interactive approver, study is unavailable (oversized output truncates), and
// delete is disabled.
type headlessDeps struct{}

func (headlessDeps) Outline(string, int) (string, error) {
	return "", errors.New("outline unavailable: no session")
}
func (headlessDeps) SeedBudget() int { return StudySeedBudget }
func (headlessDeps) RunSubagent(context.Context, Subagent, string) (string, error) {
	return "", errors.New("study unavailable: no session")
}
func (headlessDeps) Summarize(context.Context, string, string, int) (string, bool, error) {
	return "", false, errors.New("summarize unavailable: no session")
}
func (headlessDeps) SummarizeText(context.Context, string, string, int) (string, bool, error) {
	return "", false, errors.New("summarize unavailable: no session")
}
func (headlessDeps) GateShell(ctx context.Context, command string) (string, bool) {
	// The headless stub has no session, so no taint state: the classifier
	// note is "" (issue #102 threads the session's taint through the real
	// gate only, and there is no judge call here either — fn is nil).
	v := shellrisk.Classify(ctx, command, "", nil)
	switch v.Level {
	case shellrisk.Safe:
		return "", true
	case shellrisk.Blocked:
		return shellrisk.RefusedMessage(v.Reason), false
	default: // Risky — no interactive approver in a headless context.
		return shellrisk.BlockedMessage(v.Reason), false
	}
}
func (headlessDeps) AllowDelete() (string, bool) { return "", false }
func (headlessDeps) Quiet() bool                 { return false }
func (headlessDeps) MemoryWrite(string, string, string) (string, error) {
	return "", errors.New("memory unavailable: no session")
}
func (headlessDeps) MemoryRead(string, string) (string, error) {
	return "", errors.New("memory unavailable: no session")
}
func (headlessDeps) MemorySearch(string, string) (string, error) {
	return "", errors.New("memory unavailable: no session")
}
func (headlessDeps) MemoryForget(string, string) (string, error) {
	return "", errors.New("memory unavailable: no session")
}
func (headlessDeps) Recall(string) (string, error) {
	return "", errors.New("recall unavailable: no session")
}
func (headlessDeps) IsToolEnabled(string) bool                   { return true }
func (headlessDeps) ValidateToolCall(tc ToolCall) (bool, string) { return true, "" }
func (headlessDeps) RemoveOutlineEntry(string) bool              { return false }
func (headlessDeps) OutlineLen() int                             { return 0 }
func (headlessDeps) MergeOutlineEntries(string, string) (string, error) {
	return "", errors.New("outline unavailable: no session")
}
func (headlessDeps) AdjustWatermarks(int, int) (int, int, int, int, error) {
	return 0, 0, 0, 0, errors.New("watermark adjustment unavailable: no session")
}
func (headlessDeps) AttributionCommit() string { return "" }

// HookMode is the post-edit hook's mode switch (issue #129 piece 2):
// off | format | all. "all" (the default, the zero value) runs the
// per-file format AND the per-package lint; "format" runs format only;
// "off" runs nothing. The ordering is deliberate — the numeric value IS
// the restrictiveness, so a monotone-down "lower" is a plain comparison
// (toward a LARGER value) and the effective mode is the MORE
// restrictive of (ceiling, session) — larger wins (moreRestrictive). A
// /hook command (or a per-call `hook: "skip"`) may LOWER a session
// toward off, but nothing RAISES it: an operator turns a slow hook down
// or off, and a mode the operator never configured (less restrictive than
// the ceiling) is unreachable.
type HookMode int

const (
	HookModeAll    HookMode = iota // format + per-file/per-package lint (default)
	HookModeFormat                 // format only, no lint
	HookModeOff                    // nothing runs
)

// hookMode is the package-internal spelling of HookMode (the REPL /hook
// command and every other internal call site can use either).
type hookMode = HookMode

// ParseHookMode maps a mode value (config field, env var, REPL command) to
// its mode; the empty string is the "absent" sentinel that resolves to the
// default (all), and an unrecognized value is the safe off — a typo must
// never ENABLE a hook the operator did not name.
func ParseHookMode(s string) HookMode {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "all":
		return HookModeAll
	case "format":
		return HookModeFormat
	case "off":
		return HookModeOff
	}
	return HookModeOff
}

// activeCeiling is the process-wide configured ceiling. cmd/cortex installs
// it once per process (SetHookCeiling, from the resolved config); tests that
// pin the resolution install/restore it around the call, the way the Limits
// tests save/restore the package vars.
var activeCeiling = HookModeAll

// SetHookCeiling installs the process-wide mode ceiling (cmd/cortex calls it
// once at session construction, after resolving env > project > user).
func SetHookCeiling(m HookMode) { activeCeiling = m }

// PostEditHookState is the session-scoped state of the post-edit hook
// (issue #129): the once-per-session "hook inactive: workspace not
// trusted" note flag AND the session-mode — where a /hook command has
// lowered the session below its configured ceiling (all→format→off only;
// it never raises, see PostEditHookState.SetMode). A session (a
// *CortexSession in cmd/cortex) is the unit of both "once per session" and
// "the current mode": the note fires on the first write/edit of a session
// on an untrusted workspace whose effective mode is not off and stays quiet
// afterwards, and /hook off takes effect from the next write/edit of that
// same session (silencing the note too, if it has not fired yet). The flag
// is marked consumed only when the note is actually emitted, so a session
// that gets trusted mid-session announces nothing after the flip, and a
// mode-off call (a `hook: "skip"`) leaves the slot for the next call. It is a POINTER
// behind the HookState capability so the state mutates in place on the
// session that owns it — and so a test's value-passed deps copies all
// share the same session state.
type PostEditHookState struct {
	inactiveAnnounced bool
	mode              hookMode // the session's current mode (HookModeAll = untouched)
}

// SetMode lowers the session-mode to m (all→format→off only): a REPL /hook
// command is its sole caller, and it is a monotone-down setter — an attempt
// to raise is a no-op (an operator turns the hook DOWN or off, never up).
// It does NOT clamp against the process-wide ceiling (SetHookCeiling):
// effectiveMode folds the ceiling in at read time, so a session can hold a
// mode the operator never configured — the effective mode is still
// capped, but a ceiling that is RAISED later (a future reload) does not
// silently re-widen a session the operator explicitly turned down. The
// agent has NO setter: it can only skip one call (effectiveHookMode),
// and nothing here touches trust.
func (s *PostEditHookState) SetMode(m HookMode) {
	if s == nil || m <= s.mode {
		return
	}
	s.mode = m
}

// SessionMode is the current session-mode (all when the state is nil — a
// caller with no session has no /hook to lower it from).
func (s *PostEditHookState) SessionMode() HookMode {
	if s == nil {
		return HookModeAll
	}
	return s.mode
}

// inactiveNoteDue reports whether the "hook inactive" note may still be
// announced for this session (the once-per-session flag: false once it has
// been). It is non-consuming and never announces anything itself — the
// caller marks it consumed only when the note is actually emitted, so a
// trusted workspace (which never emits the note) and a command-less edit
// (which never reaches the note) do not burn the session's one slot. It
// is the ONLY cross-call state the hook keeps: the rest of the hook is
// stateless per edit.
func (s *PostEditHookState) inactiveNoteDue() bool {
	return !s.inactiveAnnounced
}

// announceInactive marks the one-time note as announced. Called only from
// the untrusted branch of runProjectCommandHook, after the note has been
// produced and is about to be appended to the tool result.
func (s *PostEditHookState) announceInactive() {
	s.inactiveAnnounced = true
}

// moreRestrictive is the LARGER of two modes — the mode that runs LESS
// (off=2 > format=1 > all=0, so larger is more restrictive). Every
// "fold in the more restrictive" site (the ceiling, a /hook lowering, a
// per-call skip) goes through this one comparison.
func moreRestrictive(a, b HookMode) HookMode {
	if b > a {
		return b
	}
	return a
}

// effectiveMode is the hook mode a session operates in: the
// more-restrictive of the configured ceiling and the session's current
// mode. Both together are monotone-down from the config — nothing here
// can raise.
func effectiveMode(sessionMode HookMode) HookMode {
	return moreRestrictive(sessionMode, activeCeiling)
}

// EffectiveHookMode is the hook mode the session with this state operates
// in (the more-restrictive of the session-mode and the process-wide
// configured ceiling; nil state = a caller without a session, so just the
// ceiling). The REPL's /hook display and a session's hook behavior must
// agree on this value.
func EffectiveHookMode(state *PostEditHookState) HookMode {
	return effectiveMode(state.SessionMode())
}

// effectiveHookMode is the hook mode for THIS tool call: the session's
// effective mode, further lowered to off when the call itself carries
// `hook: "skip"` (the per-call opt-out — the agent lowers for one write/edit,
// never raises, and nothing here touches trust). state nil = a caller
// without a session: the ceiling directly.
func effectiveHookMode(state *PostEditHookState, skip bool) HookMode {
	m := EffectiveHookMode(state)
	if skip && m != HookModeOff {
		m = HookModeOff
	}
	return m
}

// hookStateOf extracts the session's post-edit hook state from deps (the
// PostEditHookState: the "hook inactive" flag AND the session-mode a /hook
// command lowers in place), or nil when the capability is absent (every
// existing implementor that hasn't adopted it): such a caller has no session
// to announce the untrusted note for and no session to lower for, so its
// mode is the bare ceiling (min(ceiling, all) = ceiling) and the note is not
// surfaced.
func hookStateOf(deps ToolDeps) *PostEditHookState {
	state, ok := deps.(HookStateProvider)
	if !ok {
		return nil
	}
	return state.HookState()
}

// HookStateProvider is the OPTIONAL ToolDeps capability that exposes the
// session's post-edit hook state (see PostEditHookState). It is asserted
// dynamically by hookStateOf, so every existing ToolDeps implementor is
// untouched; a session that doesn't implement it has no per-session
// announcement (the hook's untrusted note is a per-session observation,
// and a stateless caller has no session to announce it for).
type HookStateProvider interface {
	HookState() *PostEditHookState
}

// FormatHookNoter is the OPTIONAL ToolDeps capability that supplies the
// session's per-turn WRAPPER around the post-edit format hook
// (cmd/cortex's CortexSession.FormatHook, issue #219): it runs the hook
// exactly as this package's production path does and records the hook's
// outcome for the turn's measurement-only receipt. A session without it
// (subagent Toolsets, hand-built callers) has the hook run directly — the
// model-facing note is byte-identical, only the receipt recording is
// skipped.
type FormatHookNoter interface {
	FormatHook(ctx context.Context, fsPath string, hookSkip bool) string
}

// formatHookNote runs the post-edit format hook for fsPath through the
// session's wrapper when the capability is present, directly otherwise. The
// note returned is the model-facing one, byte-identical to the direct run
// in either case — the wrapper only records the note's outcome on the
// session's turn-receipt state alongside returning it. hookSkip is the
// per-call `hook: "skip"` opt-out: the wrapper must fold it into the
// effective mode the same way the direct run does (effectiveHookMode), or
// a skip on a session that implements the capability would silently run the
// formatter anyway.
func formatHookNote(ctx context.Context, deps ToolDeps, fsPath string, hookSkip bool) string {
	if noter, ok := deps.(FormatHookNoter); ok {
		return noter.FormatHook(ctx, fsPath, hookSkip)
	}
	note, _ := runProjectCommandHook(ctx, projectCommandsOf(deps), workdirOf(deps), fsPath, workspaceTrusted(deps), hookStateOf(deps), effectiveHookMode(hookStateOf(deps), hookSkip))
	return note
}

// Tool names — the canonical identifiers on the wire and in the dispatcher.
const (
	FunctionReadFile     = "read_file"
	FunctionWriteFile    = "write_file"
	FunctionEditFile     = "edit_file"
	FunctionStudy        = "study"
	FunctionAgent        = "agent"
	FunctionBash         = "bash"
	FunctionRemove       = "remove_path"
	FunctionOutline      = "outline"
	FunctionMemoryWrite  = "memory_write"
	FunctionMemoryRead   = "memory_read"
	FunctionMemorySearch = "memory_search"
	FunctionMemoryForget = "memory_forget"
	FunctionRecall       = "recall"
	FunctionFetchURL     = "fetch_url"
	FunctionWebSearch    = "web_search"
)

// objectSchema builds a JSON Schema "object" with the given properties and
// required fields. Keeps the tool definitions readable instead of nesting
// map[string]any by hand.
func objectSchema(props map[string]any, required ...string) map[string]any {
	// Emit "required": [] not null when there are no required fields: a nil
	// []string marshals to JSON null, and strict tool-call parsers (GLM-4.7-Flash
	// on llama.cpp) reject "required": null with "type must be array, but is
	// null" when generating their constrained grammar. [] is also the correct
	// JSON Schema for "no required properties".
	if required == nil {
		required = []string{}
	}
	return map[string]any{
		"type":       "object",
		"properties": props,
		"required":   required,
	}
}

func stringProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func boolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func newTool(name, desc string, params map[string]any) Tool {
	return Tool{Type: "function", Function: ToolFunction{Name: name, Description: desc, Parameters: params}}
}

// --- Tool declarations --------------------------------------------------

// ReadFile is the read_file tool declaration: reads a whole file (or, above
// the curation budget, its structural outline) or an exact 1-indexed line range.
var ReadFile = newTool(FunctionReadFile,
	"Read a file, or an exact line range of one. With just a path: the whole "+
		"file, unless it's too large — then its structural outline (declarations/"+
		"headings/sections with line spans, whatever the file type supports) comes "+
		"back instead. With start/end: exactly those 1-indexed lines, which bypasses "+
		"the size limit — the precise way to pull one declaration after a "+
		"skeleton/outline/study points you at its line span. An image file "+
		"(png/jpeg/gif/webp) read whole attaches as an image part for vision "+
		"models (refused for a text-only model or over the size cap); a ranged "+
		"read of an image is refused.",
	objectSchema(map[string]any{
		"path":  stringProp("Path to the file to read, relative to the working directory."),
		"start": map[string]any{"type": "integer", "description": "Optional: 1-indexed first line to read. When set, only the line range is returned (the size limit does not apply)."},
		"end":   map[string]any{"type": "integer", "description": "Optional: 1-indexed last line (inclusive). Defaults to a bounded window after start when omitted."},
	}, "path"))

// WriteFile is the write_file tool declaration: writes (creating or
// overwriting) the full contents of a file at a given path.
var WriteFile = newTool(FunctionWriteFile,
	"Write content to a file at the given path, creating or overwriting it.",
	objectSchema(map[string]any{
		"path":    stringProp("Path to the file to write."),
		"content": stringProp("The full contents to write to the file."),
		"hook":    stringProp("Optional: \"skip\" skips the post-edit format/lint hook for this call only (never raises it, never affects trust)."),
	}, "path", "content"))

// EditFile is the edit_file tool declaration: exact-match (whitespace-
// tolerant on retry) find/replace against an existing file, single edit or
// an atomic batch via the edits array.
var EditFile = newTool(FunctionEditFile,
	"Replace text in a file. Matching is exact first; if that finds nothing it "+
		"retries ignoring leading/trailing whitespace, so indentation needn't be "+
		"byte-perfect. old_string must still resolve to exactly one place unless "+
		"replace_all is set. Prefer this over write_file for changes to an existing "+
		"file. To make several changes at once, pass an `edits` array — they apply "+
		"in order and atomically (all succeed or the file is left untouched). The "+
		"result reports lines removed/added, warns when an edit removes more "+
		"lines than it adds, and includes the current changed region (line- "+
		"numbered) so your view of the file stays in sync. A landed edit that "+
		"removes a line with a conditional, return, or panic/lock-adjacent shape "+
		"(if/else/for/switch/case/return/panic/lock — the shapes of a safety "+
		"guard) that does not reappear in the replacement's added lines appends a "+
		"\"GUARD DROPPED\" WARNING naming the dropped line, so a large block edit that "+
		"silently removes a guard is surfaced in the observation. On a failure, the "+
		"error lists the line numbers of every match (ambiguity) or the closest "+
		"region in the file — the file's CURRENT content, not your possibly-stale "+
		"view, copy from it — so you can correct the edit without a separate read; "+
		"a not-found names that your old_string does not match the file as it is "+
		"now, without asserting a cause (it may be stale, or mistyped or copied "+
		"from elsewhere). If the only difference is whitespace (e.g. a formatter "+
		"re-aligned the span's interior spacing), the error says \"only whitespace differs\", "+
		"points at that region's current lines, and refuses to land the edit — copy "+
		"the region exactly and retry.",
	objectSchema(map[string]any{
		"path":        stringProp("Path to the file to edit."),
		"old_string":  stringProp("Text to find (single edit). Include enough context to be unique; indentation may differ from the file."),
		"new_string":  stringProp("Replacement text (single edit). Required; pass \"\" to delete old_string."),
		"replace_all": boolProp("Replace every occurrence instead of requiring a unique match. Default false."),
		"hook":        stringProp("Optional: \"skip\" skips the post-edit format/lint hook for this call only (never raises it, never affects trust)."),
		"edits": map[string]any{
			"type":        "array",
			"description": "Optional: multiple edits applied in order, atomically. When set, the top-level old_string/new_string are ignored.",
			"items": objectSchema(map[string]any{
				"old_string":  stringProp("Text to find; indentation may differ from the file."),
				"new_string":  stringProp("Replacement text. Required; pass \"\" to delete."),
				"replace_all": boolProp("Replace every occurrence. Default false."),
			}, "old_string", "new_string"),
		},
	}, "path"))

// StudyTool is the study tool declaration: hands a path + goal to the
// read-only Study subagent and returns its digest.
var StudyTool = newTool(FunctionStudy,
	"Study a file or directory against a goal and get back a digest. A read-only "+
		"subagent is handed a structural map of the target plus your goal; it reads the "+
		"relevant parts itself and reports what it found — you don't get the raw file. "+
		"Prefer this over read_file for large files, for whole packages/directories, or "+
		"whenever you want code explained relative to a goal. The more specific the "+
		"goal, the tighter the subagent reads.",
	objectSchema(map[string]any{
		"path": stringProp("Path to the file or directory to study."),
		"goal": stringProp("What you want to learn — the subagent reads the parts relevant to this and answers it."),
	}, "path"))

// AgentTool is the agent tool declaration: hands a bounded unit of
// implementation work (read/write/edit/bash) to the Agent subagent.
var AgentTool = newTool(FunctionAgent,
	"Hand off one bounded unit of implementation work to a subagent: it reads, "+
		"edits, and verifies (build/test via bash) against your goal, then reports "+
		"what it did. Unlike study (read-only), agent can write files and run "+
		"commands — use it to delegate a self-contained change you don't need to "+
		"drive step by step yourself. The more specific the goal, the tighter the scope.",
	objectSchema(map[string]any{
		"path":  stringProp("Path to the file or directory the work is scoped to."),
		"goal":  stringProp("The unit of work to do — what to change, and how to verify it."),
		"model": stringProp("Model to run the subagent on; omit to run it as the model you are currently running as."),
	}, "path"))

// OutlineTool is the outline tool declaration: renders a path's structural
// map (files/subdirs, or top-level declarations with line spans) to a
// token budget, without reading file contents.
var OutlineTool = newTool(FunctionOutline,
	"Map a path structurally without reading its contents, filled breadth-first to "+
		"a token budget. A directory lists its files/subdirs; a file lists its "+
		"top-level units (funcs, types, sections) each with a line span — so you can "+
		"read_file exactly the part you need. Cheap, high-signal orientation; outline "+
		"a path before reading it. Respects .gitignore and skips vendor/build dirs "+
		"and secrets.",
	objectSchema(map[string]any{
		"path":   stringProp("Directory or file to outline, relative to the working directory. Default: the whole project ('.')."),
		"budget": map[string]any{"type": "integer", "description": "Optional token budget for how much structure to expand (default a few thousand). A bigger budget expands more files/subdirs."},
	}, "path"))

// Bash is the bash tool declaration: runs a shell command behind the
// shellrisk gate (safe runs, risky prompts, blocked refuses).
var Bash = newTool(FunctionBash,
	"Run a shell command via bash (pipes, redirects, and chaining are supported). A risk gate assesses each command: safe commands run immediately, risky ones (deletes, pushes, installs, network calls) need approval, and catastrophic ones are refused. Reading and searching files with the shell (cat, sed -n, grep, head, tail) is fine, as are scratch files outside the repository or not tracked by git; read_file/outline/grep are also available (read_file for sized, quote-aware reads). Shell rewrites of tracked repository files (sed -i, ed, perl -pi, awk, python -c, > redirects, tee) are reported on the result — use edit_file or write_file for those (diff display + post-edit hook), and remove_path for deletes.",
	objectSchema(map[string]any{
		"command": stringProp("The command to run, e.g. 'make test' or 'ls src'."),
	}, "command"))

// RemoveTool is the remove_path tool declaration: deletes a file or
// directory, confined to the workspace (.git/.cortex/root refused).
var RemoveTool = newTool(FunctionRemove,
	"Delete a file or directory (recursively). Confined to the workspace: paths "+
		"that escape it, the workspace root itself, and .git/.cortex are refused. "+
		"In a git repo prefer `git rm` for tracked files; use this for untracked "+
		"files or directories.",
	objectSchema(map[string]any{
		"path": stringProp("Path to delete, relative to the working directory."),
	}, "path"))

// --- memory tools -------------------------------------------------------
//
// The four model-driven memory tools over the free-form note store
// (internal/memory). The model curates its own durable notes; the only
// mechanical seam is the index injected at turn start. See docs/memory-tools.md.

// scopeProp is the optional scope arg shared by all four memory tools
// (docs/cross-source-learning.md piece 1): "project" (this codebase, the
// default) or "user" (every project on this machine — reserve for facts
// true everywhere, not just here).
func scopeProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": []string{"project", "user"}}
}

// MemoryWriteTool is the memory_write tool declaration: saves or updates a
// durable, free-form note by name in the model-driven memory store.
var MemoryWriteTool = newTool(FunctionMemoryWrite,
	"Save a durable note — only for what would change how you act in a future session "+
		"and that the code, git history, and journal don't already record: a decision and "+
		"its why, a standing constraint, a user preference. Rare by design; most turns "+
		"produce nothing worth saving. Pick a short kebab-case name; writing an existing "+
		"name updates that note (don't duplicate). Notes are timestamped automatically.",
	objectSchema(map[string]any{
		"name":    stringProp("Short kebab-case identifier for the note, e.g. 'auth-token-rotation'. Reusing a name updates that note."),
		"content": stringProp("The note body — free-form prose. State the fact and, where it helps, a pointer to the source (a file path, a journal turn)."),
		"scope":   scopeProp("Optional: \"project\" (default, this codebase) or \"user\" (true across every project — rare)."),
	}, "name", "content"))

// MemoryReadTool is the memory_read tool declaration: reads one memory
// note in full by name.
var MemoryReadTool = newTool(FunctionMemoryRead,
	"Read one memory note in full by name (names are listed in the memory index).",
	objectSchema(map[string]any{
		"name":  stringProp("The note's name, as shown in the memory index."),
		"scope": scopeProp("Optional: \"project\" or \"user\". Omitted checks project first, then user (a project note of the same name wins)."),
	}, "name"))

// MemorySearchTool is the memory_search tool declaration: keyword-searches
// memory note names and bodies, returning matching names with one-line hooks.
var MemorySearchTool = newTool(FunctionMemorySearch,
	"Search memory notes by keyword and get back matching names with one-line hooks "+
		"and their last-updated date. Use it to find a note when the index is long; "+
		"then memory_read the ones that look relevant.",
	objectSchema(map[string]any{
		"query": stringProp("Keywords to match against note names and bodies."),
		"scope": scopeProp("Optional: \"project\" or \"user\". Omitted searches both, tagging each result's tier."),
	}, "query"))

// MemoryForgetTool is the memory_forget tool declaration: deletes a memory
// note by name.
var MemoryForgetTool = newTool(FunctionMemoryForget,
	"Delete a memory note by name — use when a note is wrong or obsolete and should "+
		"no longer be recalled.",
	objectSchema(map[string]any{
		"name":  stringProp("The note's name, as shown in the memory index."),
		"scope": scopeProp("Optional: \"project\" (default) or \"user\" — deletes only from that tier."),
	}, "name"))

// RecallTool is the recall tool declaration: resolves a session-outline
// citation back to its verbatim messages, or a budgeted digest of them.
var RecallTool = newTool(FunctionRecall,
	"Fetch the verbatim messages behind a session-outline citation (the [@session/…#m…-…] coordinates on demoted turns). Use it when the outline line is not enough and you need the raw detail of an older turn. Pass budget to get a compact digest instead of the raw messages when the gist is enough.",
	objectSchema(map[string]any{
		"citation": stringProp("The citation exactly as it appears in the outline, e.g. @session/20260701-143210#m12-19."),
		"budget":   map[string]any{"type": "integer", "description": "Optional: return a digest at roughly this many tokens instead of the raw messages."},
		"goal":     stringProp("Optional, with budget: what the digest should focus on. Default: the turn's key facts and decisions."),
	}, "citation"))

// FetchURLTool is the fetch_url tool declaration: fetches bounded readable
// text from a public HTTP(S) URL (local/private destinations refused).
var FetchURLTool = newTool(FunctionFetchURL,
	"Fetch readable text from a public HTTP(S) URL. Responses are size-bounded; HTML scripts and styles are removed. Private and local network addresses are refused.",
	objectSchema(map[string]any{
		"url": stringProp("The public http or https URL to fetch."),
	}, "url"))

// WebSearchTool is the web_search tool declaration: searches the public web
// and returns ranked results with titles, URLs, and snippets.
var WebSearchTool = newTool(FunctionWebSearch,
	"Search the public web and return compact ranked results with titles, URLs, and snippets. Use fetch_url to read a promising result in full.",
	objectSchema(map[string]any{
		"query":       stringProp("Search terms."),
		"max_results": map[string]any{"type": "integer", "description": "Maximum results to return (default 5, maximum 10)."},
	}, "query"))

// All is the coder's full tool set, in declaration order. project_index is gone
// — outline (the structural map) and grep (the content locator) replace it.
var All = []Tool{ReadFile, WriteFile, EditFile, ApplyPatch, Study.AsTool(), Agent.AsTool(), OutlineTool, GrepTool, Bash, RemoveTool,
	MemoryWriteTool, MemoryReadTool, MemorySearchTool, MemoryForgetTool, RecallTool, WebSearchTool, FetchURLTool,
	ContextEvictTool, ContextMergeTool, ContextAdjustWatermarksTool, ScanLandscapeTool}

// Study is the one subagent profile today (the profile shape + runner live in
// study.go). Read-only: outline/grep/read_file only — no write/edit/bash/remove,
// no study (no recursion), no memory_write (writing notes is the coder's job, not
// a read-only researcher's). MaxTokens is mandatory (the runaway backstop); a
// profile that left it unset would reintroduce the 2026-06-28 north runaway.
var Study = Subagent{
	Name:   "study",
	Role:   "study",
	System: studySystem,
	Tools:  []Tool{OutlineTool, GrepTool, ReadFile},
	// MaxTokens is task-fit, not the model max. Keep it low enough that a
	// reasoning-model spiral reaches the clamp quickly and leaves wall-clock room
	// for runLoop's salvage re-ask, while still clearing the normal concise digest
	// path (~1–3k output in the live eval).
	Bounds:      agent.Bounds{MaxTokens: 8_192, MaxIter: 12, ReadBudgetBytes: 96_000},
	Declaration: StudyTool,
	Seed:        StudySeed,
	DepthCap:    0, // cannot spawn subagents — see GOAL.md §3 slice 2 / Subagent.DepthCap.
}

// Agent is the general implementation-work subagent profile — GOAL.md §3
// slice 3b, decisions settled in docs/agent-tool.md. Unlike Study (read-only:
// outline/grep/read_file), Agent can write/edit and run bash: it does one
// bounded unit of implementation work end to end (locate, change, verify),
// not just report on it. Its toolset is exactly docs/agent-tool.md decision
// 1's list — no study or agent tool is offered, so today's DepthCap: 1 (per
// decision 3) has no reachable recursion path yet; it's the cap a future
// tool grant would be bounded by, not a currently-exercised one. MaxTokens is
// mandatory (the runaway backstop), same as Study.
var Agent = Subagent{
	Name:        "agent",
	Role:        "agent",
	System:      agentSystem,
	Tools:       []Tool{OutlineTool, GrepTool, ReadFile, WriteFile, EditFile, ApplyPatch, Bash},
	Bounds:      agent.Bounds{MaxTokens: 8_192, MaxIter: 20, ReadBudgetBytes: 128_000},
	Declaration: AgentTool,
	Seed:        StudySeed,
	DepthCap:    1, // may spawn one nested subagent — see docs/agent-tool.md decision 3.
}

// Learn is the background learning-loop subagent profile — docs/learning-loop.md,
// the smallest honest slice of the historical Think/Dream design
// (docs/think-dream-eval.md), gated on that doc's Δ/ø bar. Read-mostly like
// Study (outline/grep/read_file), plus the two memory-recall tools
// (memory_read/memory_search) to check what's already saved, plus
// memory_write — the ONE write surface Learn gets, since its entire job is
// depositing durable notes the foreground coder didn't. No bash/write_file/
// edit_file (Learn never touches the filesystem beyond reading it), no
// memory_forget (retracting a note is judgment call enough to stay the
// coder's), no recursion (DepthCap 0, same as Study).
//
// UNLIKE Study and Agent, Learn is deliberately NOT Register()'d and carries
// no Declaration: it is never offered to the coder as a callable tool mid-
// conversation — its only two entry points are `cortex learn` and the loop
// scheduler's kind:"learn" firing (both cmd/cortex/learn.go), which call
// RunSubagent directly. Bounds default Study-like (subagents.learn overrides
// via Config.subagentBounds, same mechanism as Study/Agent). Runs on the
// code model unless subagents.learn.model pins another.
var Learn = Subagent{
	Name:     "learn",
	Role:     "learn",
	System:   learnSystem,
	Tools:    []Tool{OutlineTool, GrepTool, ReadFile, MemoryReadTool, MemorySearchTool, MemoryWriteTool},
	Bounds:   agent.Bounds{MaxTokens: 8_192, MaxIter: 12, ReadBudgetBytes: 96_000},
	DepthCap: 0,
}

// LearnUser is the cross-project promotion subagent profile
// (docs/cross-source-learning.md piece 1's promotion half, piece 2's link
// rules): the machine-wide counterpart to Learn. It never touches the
// filesystem or the journal — its toolset is exactly
// memory_read/memory_search/memory_write, since its whole job is deciding,
// from a mechanically-detected candidate group's note bodies plus the user
// index, whether to promote one synthesized note to the user tier. No
// outline/grep/read_file (it doesn't need code — see learnUserSystem), no
// memory_forget (retraction stays the coder's/a human's judgment call, same
// exclusion as Learn), no recursion (DepthCap 0).
//
// UNLIKE Study and Agent, LearnUser is deliberately NOT Register()'d and
// carries no Declaration: never offered to the coder as a callable tool
// mid-conversation. Its only entry points are `cortex learn --user` and the
// loop scheduler's kind:"learn"+scope:"user" firing (both
// cmd/cortex/learn_user.go), which call RunSubagent directly — same shape as
// Learn's own two entry points. Bounds default lower than Learn's (a single
// candidate group's notes, not a whole capture-window digest);
// subagents.learn_user overrides via Config.subagentBounds, same mechanism
// as Study/Agent/Learn. Runs on the code model unless
// subagents.learn_user.model pins another.
var LearnUser = Subagent{
	Name:     "learn_user",
	Role:     "learn_user",
	System:   learnUserSystem,
	Tools:    []Tool{MemoryReadTool, MemorySearchTool, MemoryWriteTool},
	Bounds:   agent.Bounds{MaxTokens: 4_096, MaxIter: 8, ReadBudgetBytes: 32_000},
	DepthCap: 0,
}

// init registers Study and Agent on the shared subagent registry so Execute's
// generic dispatch (see Lookup in Execute) resolves their tool names back to
// the right profile — the same path any future inheritor (reflect, dream)
// will use. Learn is deliberately NOT registered here — see its doc comment.
func init() {
	Register(Study)
	Register(Agent)
}

// --- Dispatcher ---------------------------------------------------------

// Execute dispatches a tool call. ctx cancels long-running tools (bash, study)
// on interrupt; deps carries session config (model, endpoint, window) that some
// tools need — study does; the file tools ignore both. It is a function (not a
// method) because ToolCall now lives in internal/agent and methods cannot be
// added to a type from another package.
func Execute(ctx context.Context, tc ToolCall, deps ToolDeps) (string, BashOutcome, error) {
	// A tool dispatched without a session (tests, non-interactive paths) runs
	// against the nil-safe headless defaults: the shell gate fails closed, study
	// is unavailable, delete is disabled. This preserves the old behavior of the
	// nil-*CortexSession receiver now that deps is an interface (a nil interface
	// would panic on the first method call).
	if deps == nil {
		deps = headlessDeps{}
	}

	// Check if tool is enabled via config. The command never ran: the
	// BashOutcome is Ran=false, so a consumer of the call's fate (the turn
	// receipt's bash recorder) never reads a disabled tool's clean result as
	// a pass.
	if !deps.IsToolEnabled(tc.Function.Name) {
		return fmt.Sprintf("%s is disabled in .cortex/config.json", tc.Function.Name), BashOutcome{}, nil
	}

	// Validate tool call (dynamic checks beyond config) — a rejection never
	// ran either.
	if ok, msg := deps.ValidateToolCall(tc); !ok {
		return msg, BashOutcome{}, nil
	}

	// Time the call and let its announcement out on the far side with the
	// elapsed time and a result (nesting.go, toolline.go). While it runs, the
	// REPL's live status row names it.
	if inSubagent() {
		beginNestedCall()
	}
	start := time.Now()
	out, outcome, err := dispatchTool(ctx, tc, deps)
	finishCall(time.Since(start), out, err)
	return out, outcome, err
}

// dispatchTool routes one tool call to its implementation. It returns the
// call's BashOutcome for a BASH call only — the outcome the bash tool
// itself computed (Ran=false for a gate refusal, a disabled tool, or a
// validation rejection; Ran=true with the process's exit code for a run) —
// and the zero outcome (which reports "not a bash call" to the caller) for
// every other tool.
func dispatchTool(ctx context.Context, tc ToolCall, deps ToolDeps) (string, BashOutcome, error) {
	name := tc.Function.Name
	switch name {
	case FunctionReadFile:
		out, err := readFile(tc, deps)
		return out, BashOutcome{}, err
	case FunctionWriteFile:
		out, err := writeFile(ctx, tc, deps)
		return out, BashOutcome{}, err
	case FunctionEditFile:
		out, err := editFile(ctx, tc, deps)
		return out, BashOutcome{}, err
	case FunctionApplyPatch:
		out, err := applyPatch(ctx, tc, deps)
		return out, BashOutcome{}, err
	case FunctionOutline:
		out, err := outlineTool(tc, deps)
		return out, BashOutcome{}, err
	case FunctionGrep:
		out, err := grep(ctx, tc, deps)
		return out, BashOutcome{}, err
	case FunctionBash:
		return bash(ctx, tc, deps)
	case FunctionRemove:
		out, err := removePath(tc, deps)
		return out, BashOutcome{}, err
	case FunctionMemoryWrite:
		out, err := memoryWrite(tc, deps)
		return out, BashOutcome{}, err
	case FunctionMemoryRead:
		out, err := memoryRead(tc, deps)
		return out, BashOutcome{}, err
	case FunctionMemorySearch:
		out, err := memorySearch(tc, deps)
		return out, BashOutcome{}, err
	case FunctionMemoryForget:
		out, err := memoryForget(tc, deps)
		return out, BashOutcome{}, err
	case FunctionRecall:
		out, err := recall(ctx, tc, deps)
		return out, BashOutcome{}, err
	case FunctionFetchURL:
		out, err := fetchURL(ctx, tc, deps)
		return out, BashOutcome{}, err
	case FunctionWebSearch:
		out, err := webSearch(ctx, tc, deps)
		return out, BashOutcome{}, err
	case FunctionContextEvict:
		out, err := contextEvict(tc, deps)
		return out, BashOutcome{}, err
	case FunctionContextMerge:
		out, err := contextMerge(tc, deps)
		return out, BashOutcome{}, err
	case FunctionContextAdjustWatermarks:
		out, err := contextAdjustWatermarks(tc, deps)
		return out, BashOutcome{}, err
	case FunctionScanLandscape:
		out, err := scanLandscape(deps)
		return out, BashOutcome{}, err
	}
	// Any registered subagent tool (study, and future inheritors reflect/dream)
	// shares this one dispatch path via the name→profile registry.
	if sa, ok := resolveProfile(name, deps); ok {
		out, err := runSubagent(ctx, tc, deps, sa)
		return out, BashOutcome{}, err
	}
	return "", BashOutcome{}, fmt.Errorf(`no available tools matching name "%s"`, name)
}

// --- Helpers shared across tools ----------------------------------------

// defaultCurationBudgetTokens is the read_file → study redirect threshold: a
// whole-file read above this is refused and redirected to study, so the
// coder gets a curated digest rather than a raw dump. Decoupled from the
// coder's window on purpose — sizing the trigger to the window let a
// big-window model read everything raw, defeating curation. (~4
// bytes/token.) Config-overridable via tools.curation_budget_tokens — see
// limits.go's active Limits and DefaultLimits().
const defaultCurationBudgetTokens = 16000

// defaultMaxToolOutput caps how much tool output we feed back into context,
// so a `cat` of a huge file (or `find` over a big tree) can't blow the
// window. Config-overridable via tools.max_tool_output.
const defaultMaxToolOutput = 10000

// printToolAction announces a tool call's action, e.g. "read_file(go.mod)".
// The line is held back and printed when the call finishes (captureAction,
// nesting.go), laid out by formatToolLine with its result on the right and
// indented one level per enclosing subagent.
//
// Gated on deps.Quiet(): headless `cortex turn --json` and the served/Discord
// sessions set it precisely so this stays off their stdout — a served turn's
// tool calls are already reported through the Progress seam (loop.go), so
// printing here too was pure duplication onto the server process's own
// console, ANSI codes included (2026-07-19). Takes just Quieter, not the
// full ToolDeps — the only capability this needs.
func printToolAction(deps Quieter, action string) {
	if deps.Quiet() {
		return
	}
	captureAction(action)
}

// --- outline ------------------------------------------------------------

// defaultOutlineBudget is the token budget the outline tool uses when the
// model omits one — a few thousand tokens of structure, enough to orient.
// Config-overridable via tools.outline_default_budget.
const defaultOutlineBudget = 4000

// outlineTool renders the structural map of a path (internal/outline). The path
// arg is optional (default "."); budget controls how much structure to expand.
func outlineTool(tc ToolCall, deps ToolDeps) (string, error) {
	path := "."
	if p, _ := tc.StringArg("path"); strings.TrimSpace(p) != "" {
		path = p
	}
	budget := active.OutlineDefaultBudget
	if n, ok := tc.IntArg("budget"); ok && n > 0 {
		budget = n
	}
	printToolAction(deps, fmt.Sprintf("outline(%s)", path))
	fsPath := resolveWorkdir(deps, path)
	text, err := outline.Render(fsPath, budget)
	if err != nil && os.IsNotExist(err) {
		// A missing path isn't a dead end (issue #142): point at outline/grep,
		// state the workspace root when the given path is absolute or outside
		// it, and offer nearby existing candidates.
		return "", pathNotFoundError(path, fsPath, workdirRootForErrors(deps))
	}
	return text, err
}

// --- subagent tools (study, and future inheritors reflect/dream) --------

// runSubagent is the shared entry point for any registered Subagent tool:
// seed the profile with the goal + an outline of the target, then run it on
// the shared engine via SubAgentRunner. An empty digest is reported explicitly
// so the caller never gets a silent "".
func runSubagent(ctx context.Context, tc ToolCall, deps ToolDeps, sa Subagent) (string, error) {
	goal, _ := tc.StringArg("goal") // optional
	path, err := tc.StringArg("path")
	noPath := sa.PathOptional && strings.TrimSpace(path) == ""
	if err != nil && !noPath {
		return "", err
	}
	// Optional per-call override; an omitted one keeps the profile's own
	// configured model (see Subagent.Model).
	if m, _ := tc.StringArg("model"); strings.TrimSpace(m) != "" {
		sa.Model = m
	}
	var seed string
	if noPath {
		if strings.TrimSpace(goal) == "" {
			return "", fmt.Errorf("%s needs a goal", sa.Name)
		}
		path, seed = "", GoalSeed(goal)
	} else {
		ol, err := deps.Outline(path, deps.SeedBudget())
		if err != nil {
			return "", err
		}
		seedFn := sa.Seed
		if seedFn == nil {
			seedFn = StudySeed
		}
		seed = seedFn(goal, path, ol)
	}
	// The subagent's own call is announced at the CALLER's level; everything
	// its loop then does prints one level in, between this line and the done
	// line below (nesting.go). Pushing here — the tool-call path — and not in
	// the session's RunSubagent is deliberate: nesting is relative to a parent
	// tool call, so a one-off `cortex study`/`cortex learn` (no parent) keeps
	// printing flat at the margin, exactly as it does today.
	printToolAction(deps, subagentAction(sa.Name, path, goal))
	flushAction()
	frame := pushNest(sa.Name)
	digest, err := deps.RunSubagent(ctx, sa, seed)
	popNest()
	printSubagentDone(deps, frame, digest, err)
	if err != nil {
		if ctx.Err() != nil && changesThings(sa.Tools) {
			return stoppedSubagentNote(ctx, sa.Name), nil
		}
		return "", err
	}
	if strings.TrimSpace(digest) == "" {
		if noPath {
			return sa.Name + " produced no digest", nil
		}
		return fmt.Sprintf("%s produced no digest for %s", sa.Name, path), nil
	}
	// A digest written from web pages is still web content to the caller:
	// frame it like a direct fetch, so it reads as data and not instructions.
	if readsWeb(sa.Tools) {
		return wrapUntrusted(digest), nil
	}
	return digest, nil
}

// --- memory -------------------------------------------------------------
//
// Thin dispatchers: argument parsing + the action line, then delegate to the
// session-backed store via ToolDeps. The session formats the result (so the
// tools package needn't import the memory types).

// scopeArg pulls the optional scope arg off a memory tool call; missing or
// unparseable is "" (each MemoryStore method's own caller-specific default —
// see MemoryStore's doc comment), never an error.
func scopeArg(tc ToolCall) string {
	scope, _ := tc.StringArg("scope")
	return scope
}

// scopeSuffix renders ", scope=user" for the tool-action line when scope is
// explicitly "user"; "" otherwise (including the default "project", which
// stays implicit to match every pre-existing action line).
func scopeSuffix(scope string) string {
	if strings.ToLower(strings.TrimSpace(scope)) == "user" {
		return ", scope=user"
	}
	return ""
}

func memoryWrite(tc ToolCall, deps ToolDeps) (string, error) {
	name, err := tc.StringArg("name")
	if err != nil {
		return "", err
	}
	content, err := tc.StringArg("content")
	if err != nil {
		return "", err
	}
	scope := scopeArg(tc)
	printToolAction(deps, fmt.Sprintf("memory_write(%s%s)", name, scopeSuffix(scope)))
	return deps.MemoryWrite(name, content, scope)
}

func memoryRead(tc ToolCall, deps ToolDeps) (string, error) {
	name, err := tc.StringArg("name")
	if err != nil {
		return "", err
	}
	scope := scopeArg(tc)
	printToolAction(deps, fmt.Sprintf("memory_read(%s%s)", name, scopeSuffix(scope)))
	return deps.MemoryRead(name, scope)
}

func memorySearch(tc ToolCall, deps ToolDeps) (string, error) {
	query, err := tc.StringArg("query")
	if err != nil {
		return "", err
	}
	scope := scopeArg(tc)
	printToolAction(deps, fmt.Sprintf("memory_search(%s%s)", query, scopeSuffix(scope)))
	return deps.MemorySearch(query, scope)
}

func memoryForget(tc ToolCall, deps ToolDeps) (string, error) {
	name, err := tc.StringArg("name")
	if err != nil {
		return "", err
	}
	scope := scopeArg(tc)
	printToolAction(deps, fmt.Sprintf("memory_forget(%s%s)", name, scopeSuffix(scope)))
	return deps.MemoryForget(name, scope)
}

// recall resolves an outline citation to its verbatim messages. With a budget
// it returns a summarizer digest at roughly that many tokens instead — a
// compressed recall for when the gist is enough (this subsumed the separate
// context_summarize tool). The citation always survives the digest.
func recall(ctx context.Context, tc ToolCall, deps ToolDeps) (string, error) {
	citation, err := tc.StringArg("citation")
	if err != nil {
		return "", err
	}
	budget, _ := tc.IntArg("budget")
	if budget <= 0 {
		printToolAction(deps, fmt.Sprintf("recall(%s)", citation))
		return deps.Recall(citation)
	}

	printToolAction(deps, fmt.Sprintf("recall(%s, budget=%d)", citation, budget))
	raw, err := deps.Recall(citation)
	if err != nil {
		return "", err
	}
	// Already within budget: nothing to compress (this also passes through
	// Recall's friendly not-found messages untouched).
	if len(raw)/4 <= budget {
		return raw, nil
	}
	goal, _ := tc.StringArg("goal")
	if goal == "" {
		goal = "What are the key facts and decisions in this turn?"
	}
	digest, _, err := deps.SummarizeText(ctx, raw, goal, budget)
	if err != nil {
		return "", fmt.Errorf("summarize failed: %w", err)
	}
	if !strings.Contains(digest, citation) {
		digest += fmt.Sprintf("\n\n[%s]", citation)
	}
	return fmt.Sprintf("digest of %s (~%d-token budget; recall without budget for the raw messages):\n\n%s",
		citation, budget, digest), nil
}

// --- read_file ----------------------------------------------------------

// defaultDefaultRangeLines is the window read_file returns when start is
// given without end — enough to see a declaration plus context without the
// model having to name an exact end. A range is bounded by construction, so
// it bypasses the whole-file size gate. Config-overridable via
// tools.read.default_range_lines.
const defaultDefaultRangeLines = 200

// defaultMaxRangeLines caps a single ranged read so a model can't ask for
// lines 1–1000000 and pull a whole large file back through the gate it
// bypassed. Config-overridable via tools.read.max_range_lines.
const defaultMaxRangeLines = 800

func readFile(tc ToolCall, deps ToolDeps) (string, error) {
	path, err := tc.StringArg("path")
	if err != nil {
		return "", err
	}
	// Filesystem access goes through the session's workdir anchor; messages
	// keep the model-visible relative path (workdir.go).
	// A default skill (an embedded SKILL.md with no filesystem backing) is
	// served from the binary before any filesystem access — the virtual
	// path it is indexed at never exists on disk. Ranged reads of a
	// default skill are refused: the text is short (one screenful) and a
	// line range over it is meaningless, like a range over an image.
	if body := defaultSkillFor(deps, path); body != "" {
		printToolAction(deps, fmt.Sprintf("read_file(%s) → default skill", path))
		if _, ok := tc.IntArg("start"); ok {
			return body + "\n(whole text above; line ranges are meaningless over a default skill's embedded text.)", nil
		}
		return body, nil
	}
	fsPath := resolveWorkdir(deps, path)
	// A directory is not a read: os.ReadFile would return a bare "is a
	// directory" error that dead-ends the model (issue #142 — the same
	// path-guessing family as the workspace note). Return a bounded listing
	// instead (like outline does for a directory) plus a "use outline/
	// read_file on a file" note so the model can orient and target a file
	// rather than dead-ending on the error. Checked BEFORE the ranged-read
	// branch below, so a directory with start/end gets the listing too.
	if info, statErr := os.Stat(fsPath); statErr == nil && info.IsDir() {
		printToolAction(deps, fmt.Sprintf("read_file(%s) → directory", path))
		return directoryListing(path, fsPath), nil
	}
	// Ranged read: exact 1-indexed lines, bypassing the size gate (a range is
	// bounded). This is the navigator's precise pull — project_index/study hands
	// back a line span, and read_file(path, start, end) reads exactly it.
	if start, ok := tc.IntArg("start"); ok && start > 0 {
		// A line range over an image is meaningless (binary bytes), and the
		// image branch below only fires on whole-file reads — refuse the ranged
		// case explicitly so a model doesn't get base64 sliced mid-frame (#217).
		if isImagePath(path, fsPath) {
			printToolAction(deps, fmt.Sprintf("read_file(%s) → image, range refused", path))
			return imageRefusal(path, imageExtType(path)) +
				"line ranges are meaningless over image bytes — read it without start/end to attach it as an image part.", nil
		}
		end, hasEnd := tc.IntArg("end")
		if !hasEnd || end < start {
			end = start + active.DefaultRangeLines - 1
		}
		return readRange(deps, path, fsPath, start, end)
	}
	// Curation budget: a whole-file read above CurationBudgetTokens is refused
	// and redirected to study, so the coder gets a CURATED digest rather than a
	// raw dump. Decoupled from the coder's window on purpose — sizing the trigger
	// to the window let a big-window model read everything raw, defeating
	// curation (2026-06-20). (~4 bytes/token.)
	if info, statErr := os.Stat(fsPath); statErr == nil {
		if estTokens := int(info.Size()) / 4; estTokens > active.CurationBudgetTokens {
			// Read the map before the territory: a too-large file (any language —
			// outline.Render's regex/prose/positional tiers cover what go/ast
			// doesn't) hands back its structural skeleton so the model can orient
			// and target a region (read_file(start,end), study for curated
			// content, or bash sed for an exact range) instead of dead-ending.
			if skel := fileSkeleton(fsPath); skel != "" {
				printToolAction(deps, fmt.Sprintf("read_file(%s) → skeleton (~%dk tokens, too large)", path, estTokens/1000))
				return fmt.Sprintf("%s is ~%d tokens — too large to read whole. Its structural outline is below; "+
					"read_file(%q, start, end) an exact span, study(%q, goal) for curated content, or read a raw range with the shell (e.g. `sed -n 'A,Bp' %s`) — any of these is fine.\n\n%s",
					path, estTokens, path, path, path, skel), nil
			}
			// outline.Render itself failed (e.g. an unreadable path) — the same
			// error readFile would hit trying to read it directly.
			return "", fmt.Errorf("%s is %d bytes (~%d tokens) — too large to read whole; use study(%q, goal) instead",
				path, info.Size(), estTokens, path)
		}
	}
	printToolAction(deps, fmt.Sprintf("read_file(%s)", path))
	data, err := os.ReadFile(fsPath)
	if err != nil {
		// A missing file isn't a dead end (issue #142): point the model at
		// outline/grep, state the real workspace root when the given path is
		// absolute or outside it, and offer nearby existing candidates.
		if os.IsNotExist(err) {
			return "", pathNotFoundError(path, fsPath, workdirRootForErrors(deps))
		}
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	// Image input (issue #217): a detected image never returns as a text
	// string — three outcomes, all named with the file type (image.go).
	if mediaType, ok := detectImage(path, data); ok {
		return imageReadResult(deps, path, mediaType, data)
	}
	return string(data), nil
}

// imageReadResult decides what an image whole-file read hands back (#217):
//   - inside a subagent (study/agent) → a refusal: the subagent's engine
//     never splices image parts onto its tool messages, so an "attached"
//     marker would tell the model about an image it cannot see.
//   - a deps that records nothing (no ImageSink owner) → the same refusal:
//     a marker with no attachment behind it is the same lie.
//   - over tools.image_max_bytes → a refusal naming type, size, and cap,
//     pointing at downscaling — no attachment, no partial image.
//   - a text-only model (deps answers ImageGate false) → a refusal naming
//     the file type and the base64 escape hatch — no attachment.
//   - otherwise → the short marker observation with the attachment
//     recorded on the deps' ImageSink (the dispatching session), so the
//     dispatcher can splice the image part onto the tool-result message
//     for the vision model.
func imageReadResult(deps ToolDeps, path, mediaType string, data []byte) (string, error) {
	if inSubagent() {
		printToolAction(deps, fmt.Sprintf("read_file(%s) → image refused (subagent)", path))
		return imageRefusal(path, mediaType) +
			"image input isn't available inside a subagent — no image part can reach the subagent's model; read it from the main conversation.", nil
	}
	sink, ok := deps.(ImageSink)
	if !ok {
		printToolAction(deps, fmt.Sprintf("read_file(%s) → image refused (no attachment owner)", path))
		return imageRefusal(path, mediaType) +
			"this dispatch has nowhere to attach an image part, so the bytes are withheld — read it from a session that can carry one.", nil
	}
	if max := active.ImageMaxBytes; len(data) > max {
		printToolAction(deps, fmt.Sprintf("read_file(%s) → image too large (%d bytes)", path, len(data)))
		return imageRefusal(path, mediaType) + fmt.Sprintf(
			"it is %d bytes, over the %d-byte image cap (tools.image_max_bytes) — downscale or crop it with bash and read the smaller file.",
			len(data), max), nil
	}
	if gate, ok := deps.(ImageGate); ok && !gate.ImageInputEnabled() {
		printToolAction(deps, fmt.Sprintf("read_file(%s) → image refused (text-only model)", path))
		return imageRefusal(path, mediaType) +
			"the bound model does not accept image input, so the bytes are withheld — route the turn to a vision-capable model (models.code.vision), or bash `base64 " + path + "` if you only need the raw encoding.", nil
	}
	part, obs := imagePartFor(path, mediaType, data)
	sink.RecordImage(part)
	return obs, nil
}

// IsImagePath reports whether a file looks like an image by extension or
// by magic bytes in its first block (the ranged-read refusal probe —
// cheap, and it must not read a whole multi-MB file just to ask).
//
// Exported for #218: the @mention loader asks the same question before
// deciding whether to load a mentioned file as an image part or attach it as
// text, and one probe is the point — a private copy of the extension table
// in the caller is how the two paths drift apart.
func IsImagePath(displayPath, fsPath string) bool {
	if _, ok := imageMediaTypes[strings.ToLower(filepath.Ext(displayPath))]; ok {
		return true
	}
	f, err := os.Open(fsPath)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 12)
	n, _ := io.ReadFull(f, buf)
	return sniffImageBytes(buf[:n]) != ""
}

// isImagePath is the package-internal spelling, kept so the ranged-read
// refusal site reads as it always did.
var isImagePath = IsImagePath

// imageExtType resolves the MIME type a refusal should name for a path
// already known to be an image; a magic-only file with an unknown
// extension falls back to the generic image type.
func imageExtType(displayPath string) string {
	if mt, ok := imageMediaTypes[strings.ToLower(filepath.Ext(displayPath))]; ok {
		return mt
	}
	return "image"
}

// directoryListing is the read_file response for a directory (issue #142): a
// bounded, ls-like listing — every direct child's name (directories marked with
// a trailing "/") — followed by a note that this is a directory, that
// read_file targets a FILE, and that outline(path) gives a deeper structural
// map when the flat listing isn't enough. The listing is bounded so a huge
// directory can't blow up the context; beyond the cap the rest are elided with
// a "grep/outline" pointer.
func directoryListing(display, fsPath string) string {
	const cap = 200
	ents, err := os.ReadDir(fsPath)
	var b strings.Builder
	if err != nil {
		// stat said directory but ReadDir failed (permissions, race) — the
		// same error a direct read would hit; don't pretend there's a listing.
		return fmt.Sprintf("%s is a directory, not a file. read_file reads a FILE; to list or map it, use outline(%q) or bash `ls %s`. (ReadDir error: %v)", display, display, display, err)
	}
	shown := 0
	for _, e := range ents {
		if shown >= cap {
			fmt.Fprintf(&b, "… +%d more — outline(%q) or grep for the rest\n", len(ents)-shown, display)
			break
		}
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		b.WriteString(name)
		b.WriteByte('\n')
		shown++
	}
	return fmt.Sprintf("%s is a directory, not a file — read_file reads a FILE. Its contents:\n\n%s\nTo go deeper, outline(%q) for a structural map, or read_file on one of the files above.", display, strings.TrimRight(b.String(), "\n"), display)
}

// readRange returns lines [start,end] (1-indexed, inclusive) of a file, capped
// at MaxRangeLines. The output carries a "@path:start-end" header so the model
// sees exactly which lines it got (and a truncation note when the request was
// clamped). Lines beyond EOF are silently dropped — asking past the end yields
// what exists, not an error. display is the model-visible path (used in the
// header and the not-found error); fsPath is the resolved path actually read.
func readRange(deps ToolDeps, display, fsPath string, start, end int) (string, error) {
	if end-start+1 > active.MaxRangeLines {
		end = start + active.MaxRangeLines - 1
	}
	data, err := os.ReadFile(fsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", pathNotFoundError(display, fsPath, workdirRootForErrors(deps))
		}
		return "", fmt.Errorf("read %s: %w", display, err)
	}
	lines := strings.Split(string(data), "\n")
	// A file ending in "\n" splits to a trailing "" that isn't a real line; drop
	// it so line numbers match the file's (and an EOF clamp lands correctly).
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	if start > len(lines) {
		return "", fmt.Errorf("%s has %d lines; start %d is past the end", display, len(lines), start)
	}
	hi := end
	if hi > len(lines) {
		hi = len(lines)
	}
	printToolAction(deps, fmt.Sprintf("read_file(%s:%d-%d)", display, start, hi))
	body := strings.Join(lines[start-1:hi], "\n")
	// Byte ceiling: the line clamp alone doesn't bound a span of VERY long lines
	// (minified JSON, journal JSONL — ~2.6 KB/line), which could return hundreds of
	// KB and blow up the context. Cap the bytes too, truncating at a line boundary
	// with a visible note so the model greps for what it needs instead.
	note := ""
	maxReadBytes := active.MaxReadBytes
	if len(body) > maxReadBytes {
		cut := maxReadBytes
		if nl := strings.LastIndexByte(body[:maxReadBytes], '\n'); nl > 0 {
			cut = nl
		}
		body = body[:cut]
		note = fmt.Sprintf("\n… [truncated at %d bytes — lines here are very long; grep for the specific text you need]", maxReadBytes)
	}
	return fmt.Sprintf("@%s:%d-%d\n%s%s", display, start, hi, body, note), nil
}

// defaultMaxReadBytes is the per-read byte ceiling — a span of very long
// lines can't return more than this regardless of its line count, so a
// single read can't explode the context. ~24 KB ≈ 6k tokens, ample for a
// real code span. Config-overridable via tools.read.max_read_bytes.
const defaultMaxReadBytes = 24000

// fileSkeleton returns the structural outline of any file (outline.Render:
// go/ast for Go, a declaration/heading regex for other languages, a prose
// paragraph split, or a positional line-window floor when nothing else
// applies) — the orientation a too-large read_file hands back in place of the
// content. "" only if outline.Render itself errors (unreadable path); the
// positional floor means a real file otherwise always yields something.
func fileSkeleton(path string) string {
	skel, err := outline.Render(path, 8000)
	if err != nil || strings.TrimSpace(skel) == "" {
		return ""
	}
	return skel
}

// --- write_file ---------------------------------------------------------

func writeFile(ctx context.Context, tc ToolCall, deps ToolDeps) (string, error) {
	path, err := tc.StringArg("path")
	if err != nil {
		return "", err
	}
	content, err := tc.StringArg("content")
	if err != nil {
		return "", err
	}
	// hook: "skip" opts OUT of the post-edit hook for this call only — the
	// agent lowers it, never raises it (the mode ceiling is unaffected), and
	// it never touches trust.
	hookArg, _ := tc.StringArg("hook")
	hookSkip := strings.TrimSpace(hookArg) == "skip"
	// Issue #102: on a tainted turn the workspace is the write boundary —
	// a page that steered the request must not get an escape-the-workspace
	// write waved through as ordinary work. Untainted turns pass through
	// untouched (today's behavior, absolute paths and all). Confined before
	// the action line prints and before any filesystem touch; the post-edit
	// hook path below is unaffected — a write that passes still hooks.
	if err := ConfineWrites(tc, deps); err != nil {
		return "", err
	}
	printToolAction(deps, fmt.Sprintf("write_file(%s, %d bytes)", path, len(content)))
	// Filesystem access goes through the session's workdir anchor; messages
	// keep the model-visible relative path (workdir.go).
	fsPath := resolveWorkdir(deps, path)
	// Read the outgoing content BEFORE the write so the diff below has a
	// before-side. A missing file reads as "" — which renderDiff shows as a
	// new file, the honest form for a create. Best-effort: an unreadable
	// existing file just yields a whole-content diff, never a failed write.
	before, diffable := priorContent(deps, fsPath)
	// The #141 large-deletion warning's before-side, read independently of the
	// diff-gating above so it survives quiet/headless sessions — where a
	// terminal diff never shows but the model still needs to hear the loss.
	// Read BEFORE the write, alongside the diff's before-side.
	warnBefore := deleteWarnBefore(fsPath)
	if err := os.WriteFile(fsPath, []byte(content), 0644); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	if diffable {
		printFileDiff(deps, before, content)
	}
	result := resultWithWarning(fmt.Sprintf("wrote %d bytes to %s", len(content), path), largeDeletionWarning(warnBefore, content))
	// Post-edit hook (issue #129): run the project's format/lint on the file
	// just written. Never fails the write — it only appends a note. The note
	// goes last: the tool's own observation about the change it applied (the
	// #141 large-deletion NOTE) comes first, then what the project's commands
	// said about the result. Trust is the hard gate (an untrusted workspace
	// runs nothing and, once per session, says so) and the mode (config /
	// env / /hook, plus this call's `hook: "skip"`) turns it down or off.
	note := formatHookNote(ctx, deps, fsPath, hookSkip)
	if note != "" {
		result += "\n" + note
	}
	// Issue #224: the write-sanity pass — for a .go file, report EVERY
	// package-name problem (duplicate package-level declarations, references
	// to names that exist nowhere) in one note, so a guessed-helper session
	// fixes all of them in one round instead of one build per error. Like
	// every post-edit observation it never fails the write; non-Go and clean
	// packages get a byte-identical result.
	if sn := writeSanityNote(fsPath, path); sn != "" {
		result += "\n" + sn
	}
	return result, nil
}

// deleteWarnBefore reads a file's current content solely for the #141
// large-deletion warning. Unlike priorContent it is NOT gated on Quiet or
// richRenderDisabled — the warning is meant to reach the model in headless
// runs, where no terminal diff is printed — so it reads the file whenever it
// exists and is small enough to matter. "" (treated as a create, no warning)
// when the file is missing, unreadable, or oversized.
func deleteWarnBefore(fsPath string) string {
	info, err := os.Stat(fsPath)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil || info.Size() > diffMaxInputBytes {
		return ""
	}
	data, err := os.ReadFile(fsPath)
	if err != nil {
		return ""
	}
	return string(data)
}

// priorContent reads a file's current contents for the diff's before-side.
// ok=false means "don't render a diff at all": output is suppressed anyway, or
// the file is unreadable, or it's too big to diff — cases where guessing ""
// would libel an overwrite as a brand-new file. A missing file is the one
// absence that IS meaningful: ("", true), which renders as a create.
func priorContent(deps Quieter, fsPath string) (string, bool) {
	if deps.Quiet() || richRenderDisabled {
		return "", false
	}
	info, err := os.Stat(fsPath)
	if os.IsNotExist(err) {
		return "", true
	}
	if err != nil || info.Size() > diffMaxInputBytes {
		return "", false
	}
	data, err := os.ReadFile(fsPath)
	if err != nil {
		return "", false
	}
	return string(data), true
}

// --- edit_file ----------------------------------------------------------

// editOp is one find/replace within an edit_file call. Several can be batched
// via the `edits` array and are applied in order to the evolving content.
type editOp struct {
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
}

// EditFile replaces text in a file. The safety property is a UNIQUE match:
// missing means the edit is wrong, ambiguous means we'd be guessing — both come
// back as observations the model can correct. Matching is exact first, then
// whitespace-tolerant (so a model that mis-indents old_string still lands the
// edit). replace_all relaxes uniqueness for renames; an `edits` array applies
// several changes atomically — if any fails the file is left untouched.
func editFile(ctx context.Context, tc ToolCall, deps ToolDeps) (string, error) {
	var a struct {
		Path       string   `json:"path"`
		OldString  string   `json:"old_string"`
		NewString  string   `json:"new_string"`
		ReplaceAll bool     `json:"replace_all"`
		Edits      []editOp `json:"edits"`
		// Hook opts OUT of the post-edit hook for this call only (`"skip"`);
		// the agent lowers it, never raises it — the mode ceiling is untouched,
		// as is trust.
		Hook string `json:"hook"`
	}
	// present records which edits carried new_string at all. An absent
	// new_string is NOT an empty one: a model that drops the argument means
	// to replace, not delete, so treating absence as "" silently deleted
	// code (the gpt-oss probe, 2026-10-13). Deleting takes an explicit "".
	var present struct {
		NewString *string `json:"new_string"`
		Edits     []struct {
			NewString *string `json:"new_string"`
		} `json:"edits"`
	}
	if s := strings.TrimSpace(tc.Function.Arguments); s != "" {
		if err := json.Unmarshal([]byte(s), &a); err != nil {
			return "", fmt.Errorf("parse edit_file args: %w", err)
		}
		_ = json.Unmarshal([]byte(s), &present)
	}
	if a.Path == "" {
		return "", fmt.Errorf("path is required")
	}
	hookSkip := strings.TrimSpace(a.Hook) == "skip"

	// Issue #102: the tainted-turn write boundary, same as writeFile —
	// escape paths are rejected before any filesystem touch; untainted
	// calls and the post-edit hook path are unchanged.
	if err := ConfineWrites(tc, deps); err != nil {
		return "", err
	}

	edits := a.Edits
	multi := len(edits) > 0
	if !multi {
		if a.OldString == "" {
			// A single-edit call that carries neither old_string nor an edits
			// array is missing its whole edit payload. Naming "old_string must
			// not be empty" here (as applyEdit would) describes a different
			// mistake and sends the model to retry the same shape. Point at the
			// missing field with an example so the retry lands on the first try.
			return "", fmt.Errorf("no edit specified: set old_string and new_string, or pass an edits array like {\"edits\":[{\"old_string\":\"...\",\"new_string\":\"...\"}]}")
		}
		if present.NewString == nil {
			return "", fmt.Errorf("new_string is missing: pass the replacement text, or new_string \"\" to delete old_string")
		}
		edits = []editOp{{OldString: a.OldString, NewString: a.NewString, ReplaceAll: a.ReplaceAll}}
		printToolAction(deps, fmt.Sprintf("edit_file(%s)", a.Path))
	} else {
		for i, e := range present.Edits {
			if e.NewString == nil {
				return "", fmt.Errorf("edit %d: new_string is missing: pass the replacement text, or new_string \"\" to delete old_string", i+1)
			}
		}
		printToolAction(deps, fmt.Sprintf("edit_file(%s, %s)", a.Path, CountNoun(len(edits), "edit")))
	}

	// Filesystem access goes through the session's workdir anchor; messages
	// keep the model-visible relative path (workdir.go).
	fsPath := resolveWorkdir(deps, a.Path)
	info, err := os.Stat(fsPath)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", a.Path, err)
	}
	data, err := os.ReadFile(fsPath)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", a.Path, err)
	}
	content := string(data)

	// Apply all edits in memory; only touch disk if every one succeeds.
	total := 0
	for i, e := range edits {
		updated, n, err := applyEdit(content, e.OldString, e.NewString, e.ReplaceAll)
		if err != nil {
			if multi {
				return "", fmt.Errorf("%s edit %d: %w", a.Path, i+1, err)
			}
			return "", fmt.Errorf("%s: %w", a.Path, err)
		}
		content = updated
		total += n
	}

	if err := os.WriteFile(fsPath, []byte(content), info.Mode()); err != nil {
		return "", fmt.Errorf("write %s: %w", a.Path, err)
	}
	editsNoun := ""
	if multi {
		editsNoun = CountNoun(len(edits), "edit")
	}
	return finishFileEdit(ctx, deps, a.Path, fsPath, string(data), content, editsNoun, total, hookSkip), nil
}

// finishFileEdit is everything after an in-place edit has landed on disk —
// shared by edit_file and apply_patch's Update sections so both report a
// change identically: the diff under the action line, the removal/guard
// warnings and changed-region snippet in the result, then the post-edit hook
// and write-sanity notes. path is the model-visible path, fsPath the
// resolved one; editsNoun is "" for a single edit ("2 edits"/"3 hunks"
// otherwise).
func finishFileEdit(ctx context.Context, deps ToolDeps, path, fsPath, before, after, editsNoun string, total int, hookSkip bool) string {
	// The edit landed: show WHAT changed under the action line. The caller
	// already holds both sides in memory, so the diff costs nothing but the
	// rendering.
	printFileDiff(deps, before, after)
	// Issue #141: a large deletion is the shape of the #127 incident (a test
	// file sed'd away); the model sees it named in its own observation, not
	// just as a diff on a terminal a headless run has. Both sides are already
	// in memory here, so the check costs nothing.
	warn := largeDeletionWarning(before, after)
	// Issue #173: the model's view of the file is stale after every edit
	// (earlier edits in the same session changed it). Return a bounded
	// snippet of the current changed region so the model's next edit anchors
	// on the file's actual content, not the view it held before this call.
	msg := editResultMessage(path, editsNoun, CountNoun(total, "replacement"), before, after)
	msg += changedRegionSnippet(before, after)
	result := resultWithWarning(msg, warn)
	// Post-edit hook (issue #129): run the project's format/lint on the file
	// just edited. Never fails the edit — it only appends a note. The note
	// goes last: the tool's own observations about the change it applied
	// (the #153 line delta and removal WARNING, then the #141 large-deletion
	// NOTE) come first, then what the project's commands said about the
	// result. Trust is the hard gate (an untrusted workspace runs nothing and,
	// once per session, says so) and the mode (config / env / /hook, plus this
	// call's `hook: "skip"`) turns it down or off.
	note := formatHookNote(ctx, deps, fsPath, hookSkip)
	if note != "" {
		result += "\n" + note
	}
	// Issue #224: the write-sanity pass, same as writeFile — every package-
	// name problem in one note, never a veto, byte-identical for non-Go.
	if sn := writeSanityNote(fsPath, path); sn != "" {
		result += "\n" + sn
	}
	return result
}

// editResultMessage renders the model-facing result for a landed edit. Beyond
// the "edited N (M replacement)" summary it reports the lines removed/added —
// the thing the TTY-only diff doesn't put into context. A replacement that
// drops more than it adds is the shape of the silent code loss from #152 (an
// edit that succeeds but removes code the model didn't mean to touch), so when
// the edit removes meaningfully more lines than it adds, the result appends a
// warning to make the loss visible where the model actually reads it.
func editResultMessage(path, editsNoun, replNoun, before, after string) string {
	removed, added := lineDelta(before, after)
	delta := fmt.Sprintf("%-d/%+d lines", -removed, added)
	summary := replNoun
	if editsNoun != "" {
		summary = editsNoun + ", " + replNoun
	}
	msg := fmt.Sprintf("edited %s (%s, %s)", path, summary, delta)
	if removed > added && removed >= 2 {
		msg += fmt.Sprintf("; WARNING: removed %d lines and added %d — re-read the edited region below (or with read_file) to confirm nothing was meant to stay", removed, added)
	}
	// The guard-drop check is meaningless for prose files (a README line like
	// "This is for users" is not a safety guard); gate it on the extension so
	// it only inspects files written in a source language.
	if guardCodeFile(path) {
		msg += guardDropWarning(before, after)
	}
	return msg
}

// guardCodeFile reports whether path names a source-code file, the only
// place a dropped if/for/return/Lock line is a safety guard. Anything that is
// plain prose or config (.md, .txt, .rst, .yaml, .yml, .json, .toml, .ini, .cfg
// …) is excluded so an English sentence in a README never raises the warning.
func guardCodeFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".md", ".markdown", ".txt", ".rst", ".yaml", ".yml", ".json", ".toml", ".ini", ".cfg", ".conf", ".csv", ".adoc":
		return false
	}
	return true
}

// guardDropWarning is the #210 receipt for landed edits: when a replacement
// removes lines containing conditionals, returns, or panic/lock-adjacent
// shapes (if/else/for/switch/case/return/panic/lock — the shapes a safety
// guard takes) that do not reappear in the replacement, it appends a WARNING
// naming the dropped lines. This is the incident from PR #208, where a large
// block edit silently deleted the
// `subagentDepth(ctx) != 0 || cs == nil` guard from gateShell — the generic
// "removed N lines" warning fires on the same shape, but it does not tell the
// model that the dropped lines looked like a guard, which is the detail that
// prompts a check. "Reappear in the replacement" is judged against the lines
// the edit ADDED (the '+' rows of the same diff, equivalently new_string)
// with leading/trailing whitespace ignored — never against the whole file,
// because a guard line like `\t\treturn err` or `defer mu.Unlock()` that also
// sits elsewhere in the file must still count as dropped. It is silent when
// the dropped guard line reappears among the added lines (a move, not a loss)
// and for plain removals.
func guardDropWarning(before, after string) string {
	var dropped []string
	// The lines the replacement added: the '+' rows of this edit's diff. In
	// the single-edit path that is exactly new_string's lines; in the
	// edits-array path each edit's warning only sees that edit's own added
	// lines, which is the correct scope for "does it reappear in the
	// replacement".
	added := map[string]bool{}
	rows := diffRows(splitLines(before), splitLines(after))
	for _, r := range rows {
		if r.op == '+' {
			added[strings.TrimSpace(r.text)] = true
		}
	}
	for _, r := range rows {
		key := strings.TrimSpace(r.text)
		if r.op == '-' && guardLineKeyword(r.text) != "" && key != "" && !added[key] {
			dropped = append(dropped, r.text)
		}
	}
	if len(dropped) == 0 {
		return ""
	}
	if len(dropped) > 3 {
		dropped = dropped[:3]
	}
	var b strings.Builder
	b.WriteString("\nGUARD DROPPED: the replacement removed these lines that contain a conditional or return and do not reappear in the replacement's added lines:")
	for _, d := range dropped {
		line := strings.TrimSuffix(d, "\n")
		if len(line) > 80 {
			line = line[:80] + "…"
		}
		b.WriteString("\n  - " + line)
	}
	b.WriteString(" — if this was a safety guard (a check, an early return, an unlock), re-add it.")
	return b.String()
}

// guardLineKeyword reports whether a removed line is code-shaped like a
// safety guard, or "" when it is not. Only shapes that CANNOT be plain
// English prose fire: an if/for/switch/case keyword, `else`, `return`,
// `panic(`, or a `.Lock()`/`.Unlock()` call. The keyword must be the first
// token of the trimmed line (or the line's second token for `else`, as in
// `} else`), and `panic`/`Lock`/`Unlock` must be immediately followed by `(`
// — which no English sentence ever is (a README line "This is for users" or
// a string literal "wait for the lock" carries `for`/`lock` mid-line or
// without the paren and is never flagged). In code a line whose first token
// is `return` is always a return statement, so the token alone fires — a
// bare `return` as well as `return err` and `return nil, err`. A removed
// line that merely quotes such a shape inside a string literal or prose is
// not a guard candidate.
func guardLineKeyword(line string) string {
	trimmed := strings.TrimLeft(strings.TrimSuffix(line, "\n"), " \t")
	if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/*") || strings.HasPrefix(trimmed, "*") {
		return ""
	}
	fields := strings.Fields(trimmed)
	first, second := "", ""
	if len(fields) > 0 {
		first = fields[0]
	}
	if len(fields) > 1 {
		second = fields[1]
	}
	switch {
	case first == "if" || first == "for" || first == "switch" || first == "case":
		return first
	case second == "else" && (strings.HasSuffix(first, "}") || first == ")"):
		return "else"
	case first == "return":
		return "return"
	case strings.HasPrefix(trimmed, "panic("):
		return "panic"
	}
	// A .Lock()/ .Unlock() call anywhere on the line: the paren after the
	// word is what keeps prose like "wait for the lock" from matching.
	for _, needle := range []string{".Lock(", ".Unlock("} {
		if strings.Contains(trimmed, needle) {
			return "lock"
		}
	}
	return ""
}

// changedRegionSnippet renders the current content of the changed region of a
// landed edit as a bounded, line-numbered snippet — the model-facing "your
// file now looks like this" receipt that keeps the model's view of the file in
// sync after an edit (#173). The snippet shows the changed lines plus a little
// context on each side, each with its line number in the NEW file (the state
// the model will edit next against). Returns "" when there is no changed
// region to show (e.g. an empty replacement that removed the whole file).
func changedRegionSnippet(before, after string) string {
	if before == after {
		return ""
	}
	rows := diffRows(splitLines(before), splitLines(after))
	// Find the range of rows that are changed ('+' or '-').
	first, last := -1, -1
	for i, r := range rows {
		if r.op == '+' || r.op == '-' {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first < 0 {
		return ""
	}
	// Include up to 2 lines of context on each side.
	ctx := 2
	lo := first - ctx
	if lo < 0 {
		lo = 0
	}
	hi := last + ctx
	if hi >= len(rows) {
		hi = len(rows) - 1
	}
	// Cap the total snippet at 12 lines.
	const maxLines = 12
	if hi-lo+1 > maxLines {
		// Center the window on the changed region.
		mid := (first + last) / 2
		lo = mid - maxLines/2
		if lo < 0 {
			lo = 0
		}
		hi = lo + maxLines - 1
		if hi >= len(rows) {
			hi = len(rows) - 1
			lo = hi - maxLines + 1
			if lo < 0 {
				lo = 0
			}
		}
	}
	var b strings.Builder
	b.WriteString("\nCurrent changed region:")
	for i := lo; i <= hi; i++ {
		r := rows[i]
		var marker string
		var lineNum int
		switch r.op {
		case '+':
			marker, lineNum = ">", r.new
		case '-':
			marker, lineNum = "-", r.old
		default:
			marker, lineNum = " ", r.new
		}
		line := strings.TrimSuffix(r.text, "\n")
		if len(line) > 80 {
			line = line[:80] + "…"
		}
		fmt.Fprintf(&b, "\n  %s%d: %s", marker, lineNum, line)
	}
	return b.String()
}

// lineDelta returns the number of lines removed and added going from before to
// after, counted from the real line diff — a replacement that swaps lines for
// the same number of different lines still removes the old ones and adds the
// new ones, so both sides go non-zero where a line-count comparison would read
// 0/+0 and stay silent (the #152 incident). It reuses the diff the TTY renders
// (diffRows), so what the model is told matches what the terminal shows.
func lineDelta(before, after string) (removed, added int) {
	for _, r := range diffRows(splitLines(before), splitLines(after)) {
		switch r.op {
		case '-':
			removed++
		case '+':
			added++
		}
	}
	return removed, added
}

// largeDeletionWarning is the #141 receipt for the tool itself: when a
// write_file or edit_file call removes most of an existing file's content,
// the observation carries a named note so the model confirms the deletion
// was intentional and mentions it in its summary. The turn-level testguard
// receipt (internal/testguard) is the harness-side complement — it says WHICH
// tests the turn removed, so the two surfaces together let a reviewer judge
// the loss rather than discover it in the diff.
//
// The threshold is 50% kept: a change that removes MORE than half the file's
// lines warns ("most of a file", the shape the issue names). A half-file cut
// or less is silent — a routine refactor should not be flagged as a loss.
// The floor (largeDeletionFloorLines) keeps small files out of the check
// entirely, where a proportion is too coarse to mean anything.
func largeDeletionWarning(before, after string) string {
	b, a := splitLines(before), splitLines(after)
	if len(b) < largeDeletionFloorLines {
		return ""
	}
	// kept < 50% of the original — i.e. more than half removed.
	if len(a)*100 >= len(b)*largeDeletionKeptPercent {
		return ""
	}
	return fmt.Sprintf("\nNOTE: this change removed most of the file's content (%d → %d lines, %d%% kept). "+
		"Confirm the deletion was intended and mention it in your summary so a reviewer can judge the loss.",
		len(b), len(a), len(a)*100/len(b))
}

// largeDeletionFloorLines is the smallest before-side the #141 large-deletion
// warning considers: below it a file is too small for a line proportion to
// mean anything (emptying a 3-line stub is a normal edit).
const largeDeletionFloorLines = 20

// largeDeletionKeptPercent is the share of a file's lines that must survive to
// avoid the #141 warning: a change that keeps less than this (removes more
// than 100−this) warns. 50% kept means the bar sits at the "most of a file"
// line the issue names — a half-file cut (50% kept) is silent, a 49%-kept
// change warns, and emptying the file always does.
const largeDeletionKeptPercent = 50

// resultWithWarning appends w to s when w is non-empty, separated by a
// newline — keeping the tools' single-line results single-line in the
// normal case.
func resultWithWarning(s, w string) string {
	if w == "" {
		return s
	}
	return s + w
}

// CountNoun renders "1 edit" / "2 edits" — naive +s pluralization, fine for the
// nouns used here (edit, replacement, call, line, turn, note).
func CountNoun(n int, noun string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// applyEdit performs one find/replace on content, returning the result and the
// number of replacements. It tries an exact substring match first; only when
// that finds nothing does it fall back to whitespace-tolerant matching, so the
// fast path is unchanged and tolerance never overrides an exact hit.
func applyEdit(content, old, new string, replaceAll bool) (string, int, error) {
	if old == "" {
		return "", 0, fmt.Errorf("old_string must not be empty")
	}
	if old == new {
		return "", 0, fmt.Errorf("old_string and new_string are identical; nothing to change. Re-read the span to see its current state rather than re-issuing the same edit")
	}
	if n := strings.Count(content, old); n > 0 {
		if replaceAll {
			return strings.ReplaceAll(content, old, new), n, nil
		}
		if n > 1 {
			// Ambiguous: list every occurrence's line so the model can see
			// exactly where each one is and add surrounding context to
			// disambiguate (or set replace_all).
			lines := matchLineNumbers(content, old, n)
			return "", 0, fmt.Errorf("old_string found %d times (at lines %s); add surrounding context to make it unique, or set replace_all", n, lines)
		}
		return strings.Replace(content, old, new, 1), 1, nil
	}
	return tolerantEdit(content, old, new, replaceAll)
}

// tolerantEdit matches old against content line-by-line ignoring whitespace,
// then re-indents the replacement to the file's actual indentation. Tier 1
// ignores only trailing whitespace; tier 2 also ignores leading indentation —
// the safer tolerance is tried first. A match must still be unique unless
// replace_all is set. So leading/trailing whitespace differences (a
// mis-indented anchor) still LAND, re-indented to the file's own indentation.
//
// Only when BOTH tiers fail does the interior-whitespace case get a distinct
// error (#210): if the span's lines equal the file's lines once all
// whitespace is collapsed — an interior realignment such as gofmt — the
// "only whitespace differs" error is returned, carrying the region's CURRENT
// lines so the model copies them exactly. That error, like the generic
// not-found, states the observable fact (old_string does not match the file
// as it is now) without asserting a cause: the span may be stale, or it may
// be mistyped or copied from elsewhere — only the model can tell which, from
// the current content it is shown.
func tolerantEdit(content, old, new string, replaceAll bool) (string, int, error) {
	fileLines := dropTrailingEmpty(strings.SplitAfter(content, "\n"))
	oldLines := dropTrailingEmpty(strings.SplitAfter(old, "\n"))
	k := len(oldLines)
	if k == 0 || k > len(fileLines) {
		return "", 0, fmt.Errorf("old_string not found: it does not match the file as it is now — it may be stale, or mistyped or copied from elsewhere. Copy the next edit from the file's CURRENT content%s%s", nearMissHint(fileLines, oldLines), notFoundDirective)
	}
	for tier := 1; tier <= 2; tier++ {
		var starts []int
		for i := 0; i+k <= len(fileLines); i++ {
			if windowMatches(fileLines[i:i+k], oldLines, tier) {
				starts = append(starts, i)
			}
		}
		if len(starts) == 0 {
			continue
		}
		if !replaceAll && len(starts) > 1 {
			lines := make([]int, len(starts))
			for i, s := range starts {
				lines[i] = s + 1
			}
			return "", 0, fmt.Errorf("old_string matches %d places (ignoring whitespace) (at lines %s); add context or set replace_all", len(starts), intListComma(lines))
		}
		return rebuildWithReplacements(fileLines, oldLines, new, starts), len(starts), nil
	}
	// The span is not in the file even ignoring leading/trailing whitespace.
	// Check the gofmt realignment case (#210) before the generic not-found
	// error: the span's lines equal the file's lines with
	// ALL whitespace ignored (interior spaces too — aligned assignments,
	// aligned comments) but differ byte-for-byte. Tier-1/2 cannot bridge
	// interior whitespace, so the edit genuinely failed, and the error can
	// name that only whitespace differs so the model copies the region
	// exactly instead of guessing.
	if wsStart, found := allWhitespaceOnlyWindow(fileLines, oldLines); found {
		return "", 0, whitespaceOnlyDiffError(fileLines, wsStart, k)
	}
	// State the observable fact, not a cause: old_string may be stale, or it
	// may be mistyped, invented, or copied from another file — the model tells
	// which from the file's CURRENT content (the closest-region hint when one
	// is near enough), and copies its next edit from there.
	return "", 0, fmt.Errorf("old_string not found: it does not match the file as it is now — it may be stale, or mistyped or copied from elsewhere. Copy the next edit from the file's CURRENT content%s%s", nearMissHint(fileLines, oldLines), notFoundDirective)
}

// allWhitespaceOnlyWindow scans for a run of fileLines whose lines equal
// oldLines when every run of whitespace is collapsed to a single space, but
// which do NOT match exactly (exact matches are handled upstream). Unlike the
// tier-1/2 tolerant match (which trims only leading/trailing whitespace),
// this catches interior whitespace differences — the gofmt realignment
// signature (#210), e.g. aligned assignments or aligned struct fields that
// the model's stale span does not have. Returns (start, true) for the first
// such window, (0, false) when none exists.
func allWhitespaceOnlyWindow(fileLines, oldLines []string) (int, bool) {
	k := len(oldLines)
	if k == 0 || k > len(fileLines) {
		return 0, false
	}
	for i := 0; i+k <= len(fileLines); i++ {
		exact := true
		onlyWS := true
		for j := 0; j < k; j++ {
			if fileLines[i+j] == oldLines[j] {
				continue
			}
			exact = false
			if collapseWS(fileLines[i+j]) != collapseWS(oldLines[j]) {
				onlyWS = false
				break
			}
		}
		if !exact && onlyWS {
			return i, true
		}
	}
	return 0, false
}

// collapseWS collapses every run of whitespace (space, tab, newline) in s to a
// single space. Two lines that collapse to the same string differ only in
// whitespace.
func collapseWS(s string) string {
	var b strings.Builder
	prev := false
	for _, r := range s {
		ws := r == ' ' || r == '\t' || r == '\n'
		if ws && prev {
			continue
		}
		if ws {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
		prev = ws
	}
	return strings.TrimSpace(b.String())
}

// whitespaceOnlyDiffError renders the "only whitespace differs" not-found
// error: it names the region, explains the whitespace is stale (e.g. gofmt
// re-aligned it), and shows the region's CURRENT content so the model's next
// call works from fresh text.
func whitespaceOnlyDiffError(fileLines []string, start, k int) error {
	line1 := start + 1
	lo := start - 1
	if lo < 0 {
		lo = 0
	}
	hi := start + k - 1
	if hi >= len(fileLines) {
		hi = len(fileLines) - 1
	}
	var b strings.Builder
	b.WriteString("\n  closest region, the file's CURRENT content (only whitespace differs — copy it exactly):")
	for i := lo; i <= hi; i++ {
		line := strings.TrimSuffix(fileLines[i], "\n")
		if len(line) > 80 {
			line = line[:80] + "…"
		}
		marker := " "
		if i == start {
			marker = ">"
		}
		fmt.Fprintf(&b, "\n  %s%d: %s", marker, i+1, line)
	}
	return fmt.Errorf("old_string not found: only whitespace differs from the file (near line %d) — the content is the same but its whitespace is stale (e.g. a formatter re-aligned it after you read it)%s%s", line1, b.String(), notFoundDirective)
}

// notFoundDirective is appended to every "old_string not found" failure so a
// failed match steers the model back toward the edit tools instead of
// scripting the change through bash (issue #201: sed/awk/inline-python edits
// skip the diff display and the post-edit hook, and damaged files were then
// "repaired" with destructive git commands).
const notFoundDirective = " — do not script this change through bash (sed/awk/python): use read_file to re-read the current span, then retry edit_file; for a whole-file rewrite use write_file."

// windowMatches reports whether a run of file lines equals the old block under
// the given tolerance tier.
func windowMatches(win, old []string, tier int) bool {
	for j := range old {
		if lineKey(win[j], tier) != lineKey(old[j], tier) {
			return false
		}
	}
	return true
}

// lineKey normalizes a line for tolerant comparison: tier 1 drops trailing
// whitespace, tier 2 drops leading and trailing whitespace.
func lineKey(line string, tier int) string {
	line = strings.TrimSuffix(line, "\n")
	if tier == 1 {
		return strings.TrimRight(line, " \t")
	}
	return strings.TrimSpace(line)
}

// rebuildWithReplacements substitutes new at each matched start (greedy,
// non-overlapping), re-indenting new from old's base indentation to the file
// region's, and preserving the trailing-newline state of the replaced span.
func rebuildWithReplacements(fileLines, oldLines []string, new string, starts []int) string {
	startSet := make(map[int]bool, len(starts))
	for _, s := range starts {
		startSet[s] = true
	}
	k := len(oldLines)
	oldBase := indentBase(oldLines)
	anchor := firstNonBlank(oldLines)
	var b strings.Builder
	for i := 0; i < len(fileLines); {
		if startSet[i] {
			fileBase := leadingWS(strings.TrimSuffix(fileLines[i+anchor], "\n"))
			repl := swapIndent(new, oldBase, fileBase)
			lastHadNL := strings.HasSuffix(fileLines[i+k-1], "\n")
			if lastHadNL && !strings.HasSuffix(repl, "\n") {
				repl += "\n"
			} else if !lastHadNL && strings.HasSuffix(repl, "\n") {
				repl = strings.TrimSuffix(repl, "\n")
			}
			b.WriteString(repl)
			i += k
			continue
		}
		b.WriteString(fileLines[i])
		i++
	}
	return b.String()
}

// swapIndent shifts new's base indentation: on each non-blank line that starts
// with oldBase, that prefix is swapped for fileBase (when oldBase is empty,
// fileBase is prepended). A no-op when the bases already match.
func swapIndent(s, oldBase, fileBase string) string {
	if oldBase == fileBase {
		return s
	}
	lines := strings.SplitAfter(s, "\n")
	for idx, ln := range lines {
		body := strings.TrimSuffix(ln, "\n")
		hadNL := strings.HasSuffix(ln, "\n")
		if strings.TrimSpace(body) == "" {
			continue // leave blank lines untouched
		}
		if strings.HasPrefix(body, oldBase) {
			body = fileBase + strings.TrimPrefix(body, oldBase)
		}
		if hadNL {
			body += "\n"
		}
		lines[idx] = body
	}
	return strings.Join(lines, "")
}

// dropTrailingEmpty removes the empty element SplitAfter leaves when the input
// ends with "\n", so line-window counts are exact.
func dropTrailingEmpty(lines []string) []string {
	if n := len(lines); n > 0 && lines[n-1] == "" {
		return lines[:n-1]
	}
	return lines
}

func firstNonBlank(lines []string) int {
	for i, l := range lines {
		if strings.TrimSpace(l) != "" {
			return i
		}
	}
	return 0
}

func indentBase(lines []string) string {
	return leadingWS(strings.TrimSuffix(lines[firstNonBlank(lines)], "\n"))
}

func leadingWS(s string) string {
	return s[:len(s)-len(strings.TrimLeft(s, " \t"))]
}

// nearMissHint returns the current content of the file region closest (by word
// overlap) to old, so a failed edit is self-correcting: the model can see what
// is actually in the file around the best-matching line and craft a corrected
// old_string without a separate read_file call. Every meaningful line of old is
// scored against every file line and the snippet anchors on the overall best
// (not just old's first line): a multi-line span whose first line is absent —
// an added context line, a stale line the turn itself replaced — still finds
// the region its other lines point at. The snippet shows at most 3 lines of
// context (the closest line plus one above and below, clipped at the file's
// edges), each with its line number. Returns "" when nothing is similar enough.
func nearMissHint(fileLines, oldLines []string) string {
	targets := make([]map[string]bool, 0, len(oldLines))
	for _, l := range oldLines {
		if t := wordSet(strings.TrimSpace(strings.TrimSuffix(l, "\n"))); len(t) > 0 {
			targets = append(targets, t)
		}
	}
	if len(targets) == 0 {
		return ""
	}
	bestIdx, bestScore := -1, 0.0
	for i, l := range fileLines {
		body := strings.TrimSpace(strings.TrimSuffix(l, "\n"))
		if body == "" {
			continue
		}
		ws := wordSet(body)
		for _, tset := range targets {
			if s := jaccard(tset, ws); s > bestScore {
				bestScore, bestIdx = s, i
			}
		}
	}
	if bestIdx < 0 || bestScore < 0.5 {
		return ""
	}
	// Render at most 3 lines of context around the closest line.
	start := bestIdx - 1
	if start < 0 {
		start = 0
	}
	end := bestIdx + 2
	if end > len(fileLines) {
		end = len(fileLines)
	}
	var b strings.Builder
	b.WriteString(" — closest region, the file's CURRENT content (re-read the file if it changed):")
	for i := start; i < end; i++ {
		line := strings.TrimSpace(strings.TrimSuffix(fileLines[i], "\n"))
		if len(line) > 80 {
			line = line[:80] + "…"
		}
		marker := " "
		if i == bestIdx {
			marker = ">"
		}
		fmt.Fprintf(&b, "\n  %s%d: %s", marker, i+1, line)
	}
	return b.String()
}

// wordSet splits text into a set of lowercased alphanumeric tokens.
func wordSet(s string) map[string]bool {
	set := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return ('a' > r || r > 'z') && ('0' > r || r > '9')
	}) {
		set[w] = true
	}
	return set
}

func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for w := range a {
		if b[w] {
			inter++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}

// matchLineNumbers returns the 1-based line numbers of the first max occurrences
// of needle in content, joined by ", ". The cap keeps a high-count ambiguity
// error bounded (the model sees enough to pick a disambiguating context).
func matchLineNumbers(content, needle string, max int) string {
	var lines []int
	pos := 0
	for i := 0; i < max; i++ {
		idx := strings.Index(content[pos:], needle)
		if idx < 0 {
			break
		}
		line := 1 + strings.Count(content[:pos+idx], "\n")
		lines = append(lines, line)
		pos += idx + len(needle)
	}
	if len(lines) == 0 {
		return "?"
	}
	return intListComma(lines)
}

// intListComma renders "a, b, c, …" from a slice of ints, capping at 10 entries
// with a trailing "…" when the slice is longer.
func intListComma(lines []int) string {
	if len(lines) > 10 {
		return strings.Join(intsToStrings(lines[:10]), ", ") + ", …"
	}
	return strings.Join(intsToStrings(lines), ", ")
}

// intsToStrings converts []int to []string of decimal representations.
func intsToStrings(lines []int) []string {
	out := make([]string, len(lines))
	for i, n := range lines {
		out[i] = fmt.Sprintf("%d", n)
	}
	return out
}

// --- remove_path --------------------------------------------------------

// RemovePath deletes a file or directory, confined to the workspace. It is the
// only deletion path (raw rm is not allowlisted): the confinement — not a
// human prompt — is the safety property, so the tool stays autonomous.
func removePath(tc ToolCall, deps ToolDeps) (string, error) {
	root, allowed := deps.AllowDelete()
	if !allowed {
		return "", fmt.Errorf("remove_path is disabled")
	}
	path, err := tc.StringArg("path")
	if err != nil {
		return "", err
	}
	// Issue #102: on a tainted turn, confine to the workspace root — the
	// deleteRoot below may be configured narrower, but the taint floor
	// applies even when the configured root is wider (or absent): an
	// escape rejected here carries ConfinePath's shape + the taint reason.
	if err := ConfineWrites(tc, deps); err != nil {
		return "", err
	}
	abs, err := confinedPath(root, path)
	if err != nil {
		return "", err
	}
	printToolAction(deps, fmt.Sprintf("remove_path(%s)", path))
	if err := os.RemoveAll(abs); err != nil {
		return "", fmt.Errorf("remove %s: %w", path, err)
	}
	return fmt.Sprintf("removed %s", path), nil
}

// confinedPath resolves p against root and verifies it stays inside it. It
// rejects absolute/`..` escapes, the root itself, the protected .git/.cortex
// trees, and symlink escapes (a path whose real parent leaves the root). The
// returned path is absolute and safe to delete.
func confinedPath(root, p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("path must not be empty")
	}
	if root == "" {
		root, _ = os.Getwd()
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve root: %w", err)
	}
	abs := filepath.Clean(p)
	if !isRooted(abs) {
		abs = filepath.Join(rootAbs, abs)
	}
	rel, err := filepath.Rel(rootAbs, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q is outside the workspace (%s)", p, rootAbs)
	}
	if rel == "." {
		return "", fmt.Errorf("refusing to delete the workspace root")
	}
	top := rel
	if i := strings.IndexRune(rel, filepath.Separator); i >= 0 {
		top = rel[:i]
	}
	if top == ".git" || top == ".cortex" {
		return "", fmt.Errorf("refusing to delete protected path %q", rel)
	}
	// Symlink-escape guard: a lexical in-root path can still point out via a
	// symlinked parent (root/link -> /etc, then "link/x"). Re-check the real
	// parent. The final component may itself be a symlink — RemoveAll deletes
	// the link, not its target, so that's safe.
	if realParent, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		rootReal, err2 := filepath.EvalSymlinks(rootAbs)
		if err2 == nil {
			if r, err := filepath.Rel(rootReal, realParent); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
				return "", fmt.Errorf("path %q escapes the workspace via a symlink", p)
			}
		}
	}
	return abs, nil
}

// --- bash ---------------------------------------------------------------

func bash(ctx context.Context, tc ToolCall, deps ToolDeps) (string, BashOutcome, error) {
	command, err := tc.StringArg("command")
	if err != nil {
		return "", BashOutcome{}, err
	}
	if strings.TrimSpace(command) == "" {
		return "", BashOutcome{}, fmt.Errorf("empty command")
	}
	// Attribution backstop BEFORE the risk gate: when attribution is on and
	// the command is a single git commit without the trailer, add it — the
	// gate must classify (and a confirm prompt must show) the command that
	// will actually run, not a pre-rewrite version of it. A commit it could
	// not safely rewrite gets attributionNote appended to its result instead.
	// The decision itself is journaled (issue #146) so compliance is measured:
	// the intent goes down here, before the gate, so a command that never runs
	// (refused) still records why it was left alone — and nothing is written at
	// all for a command that isn't a git commit.
	command, attributionNote, attributionOutcome := classifyAttribution(command, deps)
	journalAttributionIntent(deps, command, attributionOutcome)
	// attributionTrailer is what a verified receipt must find in the commit
	// message; "" (attribution off) means there is no fact to verify.
	attributionTrailer := deps.AttributionCommit()
	// In-place rewrite detection (issue #201) scans the same command the gate
	// classifies: the attribution backstop only ever touches `git commit`, so
	// the scanned command is what will actually run. The note rides BOTH
	// outcomes — a command that was refused (and made no change) still tells
	// the model what it would have touched, so the steering happens before
	// the damage, not after.
	rewriteNote := inPlaceRewriteNote(deps, command)
	// Risk gate (replaces the static allowlist). A refused/declined command
	// returns its explanation as the tool result — not an error — so the model
	// reads the reason plainly and adapts. The command NEVER RAN: a consumer
	// of the call's fate (the turn receipt's bash recorder, via Execute's
	// returned BashOutcome) sees Ran=false for this call — the gate is the
	// sole spawn point here, so the refusal means the process was never
	// started, and the result is a reason, not an exit code.
	if msg, ok := deps.GateShell(ctx, command); !ok {
		if rewriteNote != "" {
			msg += "\n" + rewriteNote
		}
		return msg, BashOutcome{}, nil
	}
	// leadBin is the first token, used only for the grep-empty heuristic below.
	leadBin := ""
	if f := strings.Fields(command); len(f) > 0 {
		leadBin = f[0]
	}
	printToolAction(deps, fmt.Sprintf("bash(%s)", command))

	// Full shell semantics via `bash -c`: pipes, redirects, and chaining all
	// work. The risk gate above (with its non-negotiable deny-floor) is what
	// keeps this safe now that a command is no longer a single inert binary.
	// The command runs in the session's workdir when one is anchored — a
	// serve/loop-hosted session's shell must act in ITS project, not wherever
	// the hosting process was started (workdir.go). runDir is that same
	// directory ("" = the process CWD) kept for the attribution HEAD reads
	// before and after the run, which must look at the repository the commit
	// actually lands in.
	runDir := workdirOf(deps)
	// attributionBeforeHEAD is HEAD as of just before the command runs, so the
	// post-run receipt can tell a commit this command made from a pre-existing
	// HEAD it merely mentions. Read only for a command the backstop recognized
	// as a commit — never for outcomeNotACommit, so a plain `ls` or `go test`
	// spawns no git process.
	attributionBeforeHEAD := ""
	if attributionOutcome != outcomeNotACommit {
		attributionBeforeHEAD, _, _ = attributionHead(runDir)
	}
	shellCmd := exec.CommandContext(ctx, "bash", "-c", command)
	// nil when no secrets are configured → inherit the environment unchanged.
	shellCmd.Env = shellEnv()
	if runDir != "" {
		shellCmd.Dir = runDir
	}
	killed := false
	shellCmd.Cancel = func() error {
		err := shellCmd.Process.Kill()
		killed = err == nil // not when the shell was already done
		return err
	}
	out, runErr := shellCmd.CombinedOutput()
	stopped := cutOff(ctx, shellCmd.ProcessState, killed)
	if shellCmd.ProcessState == nil && ctx.Err() != nil {
		// ctx ended between the gate and the spawn: no process was started.
		return "Error: not run: " + stopCause(ctx) + " before this command started", BashOutcome{}, nil
	}
	if ctx.Err() != nil && errors.Is(runErr, ctx.Err()) {
		// ctx ended just as the shell exited 0: exec reports ctx's error for a
		// command that finished.
		runErr = nil
	}
	result := string(out)
	// Oversized output is studied, not lost: the full output spills to
	// .cortex/shell/ and the model gets a cited digest plus the spill path
	// to study deeper. Truncation is only the no-study fallback.
	if len(result) > active.MaxToolOutput {
		if studied, ok := studyShellOutput(ctx, deps, command, out); ok {
			result = studied
		} else {
			result = result[:active.MaxToolOutput] + "\n...[output truncated]"
		}
	}
	// A non-zero exit is an observation, not a harness failure: hand the output
	// and exit error back to the model so it can react.
	if runErr != nil {
		// grep exits 1 to mean "no matches" — a normal, content-free result, not
		// an error. Reported as a bare "[exit error: exit status 1]" it gave the
		// model nothing to act on and it retried the same command in a loop
		// (2026-06-14). Name the empty-result case explicitly. Exit >=2 is a real
		// grep error and keeps its stderr (merged into result by CombinedOutput).
		// A REWRITE target suppresses this (the command changed something, so
		// the note is meaningful); a pure READ target does not (issue #209):
		// `grep -n Absent f.txt` is a read, and its no-match result must still
		// read as "(no matches)", not as a rewritten-file note.
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) && exitErr.ExitCode() == 1 &&
			leadBin == "grep" && strings.TrimSpace(result) == "" && !hasRewriteTarget(command) {
			return "(no matches)", BashOutcome{Ran: true, ExitCode: 1}, nil
		}
		// The process ran: the outcome is Ran=true with the process's own
		// exit code (exitErr.ExitCode(); a signal-killed run has no exit
		// status — ExitCode() reports -1 — and is mapped to 1: a failure,
		// never a pass). The outcome is what a consumer of the call's fate
		// (the turn receipt's bash recorder, via Execute's return value)
		// reads — never an inference from the marker below.
		exitCode := 1
		if exitErr != nil && exitErr.ExitCode() >= 0 {
			exitCode = exitErr.ExitCode()
		}
		if !stopped {
			result += "\n[exit error: " + runErr.Error() + "]"
		}
		// A failed command made no commit (or not one to be proud of), and a
		// stopped one is not known to have: the intent receipt stands alone,
		// with no verified fact behind it.
		if attributionNote != "" {
			result += "\n" + attributionNote
		}
		if rewriteNote != "" {
			result += "\n" + rewriteNote
		}
		if stopped {
			result += "\n" + stoppedCommandNote(ctx) // last: see OutcomeUnknown
		}
		return result, BashOutcome{Ran: true, ExitCode: exitCode}, nil
	}
	// The command succeeded: read the repository back and journal the FACT of
	// the commit it landed — SHA and whether the trailer is really in the
	// message — rather than trusting the rewrite. Only a HEAD that MOVED
	// counts: a command that mentions git commit but commits nothing (nothing
	// to commit, `|| true`) gets no receipt naming somebody else's commit.
	// No-op unless deps journal (issue #146).
	journalAttributionVerified(runDir, attributionBeforeHEAD, attributionTrailer, command, attributionOutcome, deps)
	if attributionNote != "" {
		result += "\n" + attributionNote
	}
	if rewriteNote != "" {
		result += "\n" + rewriteNote
	}
	// Post-edit hook for in-place rewrites (issue #201, step 4): the command
	// ran, so run the same format-only hook write_file/edit_file run on each
	// workdir target it touched. Never fails the bash call — it only appends
	// a note. The note rides ONLY the success path: a refused command made no
	// change, so there is nothing to format (the steering note above already
	// named the targets before the damage).
	if hookNote := inPlaceRewriteHookNote(ctx, deps, command); hookNote != "" {
		result += "\n" + hookNote
	}
	// The process ran and exited 0.
	return result, BashOutcome{Ran: true, ExitCode: 0}, nil
}

// bashStudyWindow is the consuming-model window the shell-output study is
// sized for, in tokens. Chosen so the engine's read-vs-study threshold
// (window/2 tokens, after sample headroom) sits BELOW the active
// MaxToolOutput: anything big enough to spill is always sampled into a
// bounded digest, never passed through whole — passthrough would re-create
// the context bloat the spill exists to avoid. A func (not a const) since
// MaxToolOutput is now config-resolvable at runtime.
func bashStudyWindow() int { return active.MaxToolOutput / 2 }

// spillShellOutput writes oversized command output under .cortex/shell/,
// content-addressed (same output → same file) so repeated runs of an
// unchanged command don't pile up copies.
func spillShellOutput(command string, out []byte) (string, error) {
	dir := filepath.Join(".cortex", "shell")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	head := "out"
	if f := strings.Fields(command); len(f) > 0 {
		head = f[0]
	}
	sum := sha256.Sum256(out)
	path := filepath.Join(dir, fmt.Sprintf("%s-%s.txt", head, hex.EncodeToString(sum[:])[:12]))
	if err := os.WriteFile(path, out, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// studyShellOutput turns oversized bash output into curated context instead of
// a truncation: the full output spills to .cortex/shell/ and the free-text
// summarizer folds it into a digest (errors first), with the spill path so the
// model can study it again to dig deeper. Command output has no structural map,
// so this is the summarizer path, not the navigator/engine. Returns ok=false on
// any failure so the caller degrades to plain truncation — losing the digest is
// acceptable, losing the turn is not.
func studyShellOutput(ctx context.Context, deps ToolDeps, command string, out []byte) (string, bool) {
	spill, err := spillShellOutput(command, out)
	if err != nil {
		return "", false
	}
	printToolAction(deps, fmt.Sprintf("output %d KB → summarize(%s)", len(out)/1024, spill))
	goal := fmt.Sprintf("This is the output of `%s`. What does it show? Surface errors, failures, and anomalies first.", command)
	digest, _, err := deps.Summarize(ctx, spill, goal, bashStudyWindow())
	if err != nil {
		return "", false
	}
	header := fmt.Sprintf("[%d bytes of output — summarized below; full output at %s — study(path, goal) to dig deeper]\n", len(out), spill)
	return header + digest, true
}

// --- Qwen XML tool-call recovery ---------------------------------------

// Qwen3-Coder's native tool-call format is XML-ish:
//
//	<function=NAME>
//	<parameter=PNAME>
//	VALUE
//	</parameter>
//	</function>
//
// The proxy usually normalizes this into OpenAI tool_calls, but when it doesn't
// the raw XML leaks into message content with tool_calls empty. These regexes
// let us recover it.
var (
	fnRe    = regexp.MustCompile(`(?s)<function=([^>\s]+)>(.*?)</function>`)
	paramRe = regexp.MustCompile(`(?s)<parameter=([^>\s]+)>(.*?)</parameter>`)
)

// ParseXMLToolCalls extracts Qwen-native tool calls from raw content. Returns
// nil if none are present. Each call is normalized into the same ToolCall shape
// the OpenAI path produces, so it flows through Execute unchanged.
func ParseXMLToolCalls(content string) []ToolCall {
	fnMatches := fnRe.FindAllStringSubmatch(content, -1)
	if len(fnMatches) == 0 {
		return nil
	}
	var calls []ToolCall
	for i, fm := range fnMatches {
		name, body := fm[1], fm[2]
		// All current tools take string params, so a string map marshals to the
		// same JSON-string Arguments shape the wire uses. Note: TrimSpace strips
		// the framing newlines Qwen adds — fine for paths/commands, though it
		// would also trim a deliberately trailing newline in file content.
		args := map[string]string{}
		for _, pm := range paramRe.FindAllStringSubmatch(body, -1) {
			args[pm[1]] = strings.TrimSpace(pm[2])
		}
		raw, err := json.Marshal(args)
		if err != nil {
			continue
		}
		calls = append(calls, ToolCall{
			ID:       fmt.Sprintf("xml-%d", i+1),
			Type:     "function",
			Function: FunctionCall{Name: name, Arguments: string(raw)},
		})
	}
	return calls
}

// stripToolMarkup removes tool-call markup from content so we don't print the
// raw markup after converting it to tool calls: Qwen XML blocks, any
// <function_call(s)> tags — closed or truncated — and any orphaned tag that
// a truncated reply left open (the opener with no closer). Any genuine prose
// preamble or trailing text around the markup is preserved.
func StripToolMarkup(s string) string {
	s = fnRe.ReplaceAllString(s, "")
	// A Hermes tag with a closing tag: strip the whole block.
	s = tagClosedRe.ReplaceAllString(s, "")
	// The Qwen3-Coder <tool_call> wrapper is NOT a recovery target (the payload
	// inside is the native XML shape fnRe already stripped above) — it is
	// display-only, so drop the bare wrapper markers here. Without this, a
	// reply whose content is prose + an XML block wrapped in the tags
	// would print the leftover empty wrapper after the XML strip.
	s = strings.ReplaceAll(s, "<tool_call>", "")
	s = strings.ReplaceAll(s, "</tool_call>", "")
	// A truncated tag: drop everything from the orphaned opener on — its
	// payload is the model's intended call, already recovered (or reported),
	// and keeping it would leak raw markup into the display.
	s = tagOrphanRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// tagClosedRe is a complete Hermes-style call tag (for display stripping).
var tagClosedRe = regexp.MustCompile(`(?is)<function_calls?>([\s\S]*?)</function_calls?>`)

// tagOrphanRe is a Hermes-style opening tag with no matching close (a
// truncated reply): it eats the opener and everything after it.
var tagOrphanRe = regexp.MustCompile(`(?is)<function_calls?>[\s\S]*$`)

// ToolCallsFromContent is the single entry point for recovering tool calls a
// model wrote into its reply text instead of emitting as structured
// tool_calls: the Qwen3-Coder native XML shape (ParseXMLToolCalls) and
// Hermes-style JSON calls in <function_calls> tags (ParseFunctionCallsTags).
// Returns nil when the content carries neither — a plain prose answer. The
// engine (cmd/cortex's runLoop) calls it at every response that has no
// structured tool_calls.
func ToolCallsFromContent(content string) []ToolCall {
	if calls := ParseXMLToolCalls(content); len(calls) > 0 {
		return calls
	}
	return ParseFunctionCallsTags(content)
}

// tagOpenRe matches a Hermes-style function-call OPENING tag:
//
//	<function_calls>
//	  {"name": "bash", "arguments": {"command": "ls"}}
//	</function_calls>
//
// (and the singular <function_call> spelling some gateways emit). Unlike the
// Qwen XML shape — <function=NAME><parameter=P> — the call is a JSON object
// with a "name" field and an "arguments" field that is an object (not the
// JSON-encoded string the OpenAI wire uses). The regex matches the opener only,
// without requiring the closing tag: an open model can emit the opener and its
// payload and then stop (truncated reply), and the JSON inside is still
// recoverable. ParseFunctionCallsTags decodes the JSON after each opener and
// bounds it at the next closing tag (tagCloseRe) or the end of content;
// StripToolMarkup handles the display removal (closed or orphaned tag).
var tagOpenRe = regexp.MustCompile(`(?is)<function_calls?>`)

// tagCloseRe matches a Hermes-style function-call CLOSING tag.
var tagCloseRe = regexp.MustCompile(`(?is)</function_calls?>`)

// hermesCall is one call from a Hermes-style tag: the wire names plus an
// arguments field as a JSON object.
type hermesCall struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

// ParseFunctionCallsTags extracts Hermes-style tool calls from raw content.
// Returns nil if no tag (or no parseable call inside a tag) is present.
// Each call is normalized into the same ToolCall shape the OpenAI path
// produces — arguments re-marshaled into the JSON-ENCODED-STRING Arguments
// field the wire uses — so a parsed call flows through Execute unchanged.
// The arguments object is re-marshaled as-is (its own JSON types survive):
// a string arg lands as a JSON string, a number as a JSON number — the same
// shape a native tool call's Arguments would carry.
//
// The decoder tolerates the shapes an open model actually emits: one object,
// several objects, or a JSON array, and it stops at the first non-JSON token
// or at a closing tag, so trailing prose (even with braces), a second tag,
// or a truncated closer can't sink the parse.
func ParseFunctionCallsTags(content string) []ToolCall {
	var calls []ToolCall
	n := 0
	for {
		// Locate the next tag opener; everything after it is the payload
		// (a greedy tail — the decoder below bounds the actual JSON).
		m := tagOpenRe.FindStringIndex(content)
		if m == nil {
			return calls
		}
		rest := content[m[1]:]
		// A closing tag bounds the JSON: a second tag or trailing markup must
		// not be parsed with this block's calls.
		if end := tagCloseRe.FindStringIndex(rest); end != nil {
			rest = rest[:end[0]]
		}
		d := json.NewDecoder(strings.NewReader(rest))
		var callsHere []hermesCall
		// One object, several objects, or a JSON array — decode whichever
		// shape starts (leading whitespace skipped), then stop at the first
		// non-JSON token.
		t := strings.TrimLeft(rest, " \t\r\n")
		if strings.HasPrefix(t, "[") {
			_ = d.Decode(&callsHere)
		} else {
			for {
				var c hermesCall
				if err := d.Decode(&c); err != nil {
					break
				}
				callsHere = append(callsHere, c)
			}
		}
		for _, c := range callsHere {
			if c.Name == "" {
				continue // no name: not a call (or a truncated payload)
			}
			n++
			raw, err := json.Marshal(c.Arguments)
			if err != nil {
				continue
			}
			if string(raw) == "null" {
				raw = []byte("{}") // missing or null arguments: an empty object
			}
			calls = append(calls, ToolCall{
				ID:       fmt.Sprintf("fc-%d", n),
				Type:     "function",
				Function: FunctionCall{Name: c.Name, Arguments: string(raw)},
			})
		}
		// Continue past this block so a second tag after trailing prose is
		// still recovered; a block with no parseable call simply advances.
		content = content[m[1]:]
	}
}
