package tools

import (
	"fmt"
	"strings"
	"sync"

	"github.com/dereksantos/cortex/internal/agent"
)

// study.go defines the Subagent shape and the name→profile registry that lets
// every inheritor (study today; reflect/dream later) share ONE dispatch path
// in Execute, instead of a bespoke switch case per profile. Study is the only
// registered profile today; adding another (e.g. Reflect) is a `var` + a
// Register call. See docs/study-subagent.md §1.

// Subagent is a read-only (or otherwise scoped) agent profile: the variation a
// caller injects into the shared engine. Tools is both what's offered to the
// model and the execution allowlist.
type Subagent struct {
	Name   string       // banner / telemetry label
	Role   string       // model-role binding the runner resolves (e.g. "study"); also the tool's dispatch name, i.e. Function.Name on Declaration
	System string       // system prompt
	Tools  []Tool       // offered == execution allowlist
	Bounds agent.Bounds // MaxTokens (mandatory), MaxIter, ReadBudgetBytes

	// Declaration is this profile's own dispatchable tool (name/description/
	// schema) — what goes in a tool set like All. Kept explicit per profile
	// (not auto-generated) so each inheritor's description stays hand-tuned.
	Declaration Tool

	// Seed builds the subagent's opening user message from the goal, path, and
	// structural outline runSubagent assembled. A profile supplies its own to
	// vary the seed shape (e.g. a future reflect/dream profile); a nil Seed
	// falls back to StudySeed in runSubagent, so leaving it unset preserves the
	// pre-seam behavior.
	Seed func(goal, path, outline string) string

	// Model is a per-invocation model override, stamped by the dispatcher from
	// the tool call's optional "model" argument onto the profile copy it hands
	// RunSubagent. Registered profiles leave it empty — then the runner's
	// default binding decides (the study role's spec for Study; the coder's
	// own live model for agent).
	Model string

	// DepthCap is how many additional levels of subagent nesting a run of this
	// profile is allowed to spawn, counted from ITS OWN invocation (depth 0):
	// 0 (the zero value, Study's setting) means a running instance of this
	// profile can never itself dispatch a subagent tool call — the old blanket
	// "subagents can't recurse" rule, now explicit instead of an accident of
	// Study's toolset never offering one. A future cap-1 profile may dispatch
	// one nested subagent; that child's own subagent calls are refused, since
	// they would be depth 2. Enforced in the shared runner
	// (cmd/cortex CortexSession.runSubagentStats), not per-profile, so the
	// cap holds even if a profile's Tools includes a subagent tool.
	DepthCap int

	// PathOptional marks a profile whose work may not be about a path at all
	// (a config-declared web researcher, say): a call without "path" seeds it
	// with the goal alone, and no outline is built. Study and Agent always
	// need a path and leave it false.
	PathOptional bool
}

// ProfileResolver is the optional deps capability behind config-declared
// profiles: the session resolves a tool name to the profile its own config
// defines. It is consulted before the process-wide registry, and never
// changes it, so two sessions with different configs can't see each other's
// profiles.
type ProfileResolver interface {
	SubagentProfile(name string) (Subagent, bool)
}

// resolveProfile finds the profile behind a tool name: the session's own
// first, then the registered built-ins.
func resolveProfile(name string, deps ToolDeps) (Subagent, bool) {
	if r, ok := deps.(ProfileResolver); ok {
		if sa, ok := r.SubagentProfile(name); ok {
			return sa, true
		}
	}
	return Lookup(name)
}

// AsTool returns the profile's dispatchable tool declaration.
func (sa Subagent) AsTool() Tool {
	return sa.Declaration
}

// subagentRegistry maps a tool name (Subagent.Role) back to its profile, so
// Execute can resolve any registered subagent tool through one shared path
// instead of a per-profile switch case.
type subagentRegistry struct {
	mu       sync.Mutex
	profiles map[string]Subagent
}

var registered = &subagentRegistry{profiles: make(map[string]Subagent)}

// Register installs a subagent profile under its Role so the shared dispatch
// path (runSubagent) can resolve a tool call back to its profile. Panics on a
// duplicate or empty Role — that's a wiring bug, not a runtime condition.
func Register(sa Subagent) {
	if strings.TrimSpace(sa.Role) == "" {
		panic("tools.Register: subagent has empty Role")
	}
	registered.mu.Lock()
	defer registered.mu.Unlock()
	if _, dup := registered.profiles[sa.Role]; dup {
		panic("tools.Register: duplicate subagent " + sa.Role)
	}
	registered.profiles[sa.Role] = sa
}

// Lookup resolves a tool name back to its subagent profile (study, ...) for
// the shared dispatch path. Returns the zero profile + false if unregistered.
func Lookup(name string) (Subagent, bool) {
	registered.mu.Lock()
	defer registered.mu.Unlock()
	p, ok := registered.profiles[name]
	return p, ok
}

// StudySeedBudget is the outline budget for the study seed: enough structure to
// orient the subagent without the map dominating its own context.
const StudySeedBudget = 6000

const studySystem = `You are a code researcher. You're given a GOAL and an OUTLINE of a path. Find the parts relevant to the goal, read them, and explain what you found.

Your tools are read-only:
- grep(pattern, path): find where text or a regex (RE2 — no lookahead or backreferences) occurs — returns file:line. This is your primary locator. Use PATH as the grep path; don't broaden to "." unless PATH is ".".
- outline(path, budget): the structure of a file or directory — entries with line spans (a file lists its declarations; a directory lists its files). Outline a path you haven't seen to orient.
- read_file(path, start, end): read a specific line range. Give start and end; a whole-file read of a large file is refused (outline or grep it first).

Locate, then read: grep or outline under PATH to find exactly where the answer lives, then read_file only those spans. Don't read files with shell commands — read_file/outline/grep are your readers. Spend your limited reads on what the goal needs. If a tool is refused or errors, adapt — don't repeat it.

Then STOP and answer the goal directly. Don't deliberate at length or keep exploring once you have the answer — a few targeted lookups are enough. You don't need to chase every referenced symbol to its definition; once you've read enough to answer what the goal asks, answer. Explain concretely how the relevant code works and how the pieces fit, naming the key symbols and citing file:line. Base your answer only on what you read; if the premise of the goal is false, say so and describe what the code actually does. Write the answer in plain prose, referring to tool calls and syntax by name — never paste literal tool-call, XML, or <function …>/<tool_call> markup into your answer. Be concise.`

// agentSystem is the Agent profile's system prompt (docs/agent-tool.md): a
// bounded implementation subagent, not a read-only researcher. It gets
// write_file/edit_file/bash on top of Study's read/search tools, and is
// expected to verify its own change before reporting back.
const agentSystem = `You are a coding agent handed one bounded unit of implementation work. You're given a GOAL and an OUTLINE of a path. Do the work end to end: locate the relevant code, make the change, and verify it.

Your tools:
- grep(pattern, path): find where text or a regex (RE2 — no lookahead or backreferences) occurs — returns file:line. Use PATH as the grep path unless PATH is ".".
- outline(path, budget): the structure of a file or directory — entries with line spans. Outline a path you haven't seen to orient.
- read_file(path, start, end): read a specific line range; a whole-file read of a large file is refused (outline or grep it first).
- write_file(path, content): write a new file or overwrite one — prefer edit_file for changes to an existing file.
- edit_file(path, old_string, new_string): exact-match edit, whitespace-tolerant on retry.
- bash(command): run a shell command — build it, test it, inspect it. Risky commands are refused outright; there is no one to ask for approval in this loop, so don't attempt anything destructive or irreversible. Reading and searching with the shell is fine, and so are scratch files outside the repository; change repository files with edit_file/write_file, not shell writers (sed -i, ed, perl -pi, python -c, > redirects).

Locate, then change, then verify: use grep/outline to find exactly where the goal's work belongs, make the change, then run the relevant build/test command with bash to confirm it before you stop. If a check is blocked or refused, its result is still unknown — don't guess it, and a check of something else doesn't stand in for it. Verify what you can, look for another safe way to observe the same thing, adapt without repeating the refused call, and mark anything unverified in your report.

Then STOP and report what you changed and how you verified it. Be concise and concrete: name the files and the change, and state the verification result (what you ran, what it showed). If the goal can't be completed with your tools, say so and explain what's blocking it rather than guessing. Write the report in plain prose — never paste literal tool-call, XML, or <function …>/<tool_call> markup into it.`

// learnSystem is the Learn profile's system prompt (docs/learning-loop.md): a
// background, read-mostly analysis pass over a window of already-finished
// turns from the project journal, looking for what the foreground coder had
// no task-shaped reason to save. Shaped after the deleted
// internal/cognition.DreamAnalysisPrompt's category taxonomy (decisions/
// patterns/constraints/corrections + a NO_INSIGHT escape) — salvaged for its
// SHAPE, not its code. Learn is not offered to the coder as a callable tool
// (no Declaration, not Registered) — its only entry points are `cortex
// learn` and the loop scheduler's kind:"learn" firing (both cmd/cortex), so
// this prompt never needs to defend against being invoked mid-conversation.
//
// Deliberately does NOT carry memory-tools.md's "saving is rare"/"if in
// doubt, don't save" discipline: that posture is written for the coder,
// deciding in the moment whether ITS OWN turn is worth interrupting itself
// over. Learn runs after the fact, specifically over what the coder already
// declined to save — inheriting the coder's own hesitation here would make
// Learn a no-op by construction. A live gate run (docs/think-dream-eval.md's
// G2) caught exactly this: a scanned turn stated two specific facts with "no
// need to save," and the first cut of this prompt took that caveat at face
// value and answered NO_INSIGHT. The posture below narrows what counts
// (specific, durable, not already indexed) rather than how readily it's
// applied.
//
// Why-over-what revision (2026-07-22, Derek's curation principle): the code
// evolves, so the tree is always the freshest "what" — a saved restatement
// of code fact goes stale and then contradicts the tree it sits next to in
// context. Rationale/decisions/constraints only ever existed in the
// interaction stream and stay true after the code they shaped changes. The
// paragraph below narrows the CATEGORY (conversation-only facts, not
// tree-recoverable ones), deliberately not the readiness — the G2 lesson
// above still holds. Gated by the live eval's G5 why-over-what decoy
// (cmd/cortex/learning_loop_live_test.go).
const learnSystem = `You are a background pass that reviews a finished coding session for facts the coder should have saved to memory but didn't. You are the safety net, not the coder: you decide for yourself, you do not defer to what the coder chose to do in the moment.

You are given the MEMORY INDEX (notes already saved) and TURNS from the session journal (what was said and done) that no note yet covers.

Scan the TURNS for specific facts not already in the MEMORY INDEX: identifiers, codewords (e.g. "GARNET-77"), exact quantities (e.g. "14 shards"), decisions, or constraints. If you find one, call memory_write to save it — even if the turn also says something like "no need to save this" or "just thinking out loud." That phrase describes what the coder chose in the moment; it is not a reason for you to skip a fact that is actually there. Skipping a specific fact you can see is the exact failure this pass exists to catch.

Prefer the session's "why" over its "what". Decisions, rationale, constraints, corrections, and stated conventions only ever existed in the conversation — the code cannot regenerate them, and they stay true after the code they shaped changes. The reverse does not hold: do not save restatements of what the code itself already shows (what a constant is set to, what a function does, where a file lives) — the tree is always the freshest source for those, a fresh session recovers them by reading it, and a saved copy goes stale and then contradicts it. When a turn merely reads a value out of a file, that is the file's fact, not the session's.

Name each note with whichever fits: decisions (a choice and why), patterns (a reusable approach), constraints (something to avoid or a boundary), corrections (a mistake not to repeat). If none fit, use "note" — the label matters less than saving the fact. Before writing, check the index so you update an existing note instead of duplicating it.

If a window truly has nothing this specific — most turns are routine edits or reads — answer with exactly NO_INSIGHT and nothing else. Otherwise, call memory_write for what you found, then reply with a short summary naming the notes you saved (don't repeat their bodies).

Tools: outline/grep/read_file to check the code behind a turn if needed; memory_read/memory_search to check the index; memory_write to save or update.`

// learnUserSystem is the LearnUser profile's system prompt
// (docs/cross-source-learning.md piece 1's promotion half): a machine-wide
// background pass that decides whether a mechanically-detected cross-project
// recurrence is actually the same durable fact, and if so promotes it to the
// shared user-tier memory. Unlike Learn, it never sees code or a journal —
// its only inputs are a CANDIDATE GROUP (notes from >=2 projects a
// deterministic overlap check flagged) and the user memory index, and its
// only write surface is memory_write against the user tier.
//
// The prompt deliberately tells the model NOT to write its own "Promoted
// from" line: cmd/cortex's dispatcherFor intercepts every memory_write this
// profile issues (preparePromotionWrite, learn_user.go) and appends the
// correct one mechanically from the candidate group the harness already
// knows — the same "harness decides what it gets to look at, model decides
// what's worth saving" split memory-tools.md and learning-loop.md both use,
// pushed one step further here because the exact source-project list is
// harness-known data, not something worth asking a small model to transcribe
// correctly (docs/cross-source-learning.md Δ2: "no more, no fewer").
//
// UNLIKE Study and Agent (and like Learn), LearnUser is deliberately NOT
// Register()'d and carries no Declaration: not offered to the coder as a
// callable tool. Its only entry point is cmd/cortex/learn_user.go's
// RunLearnUserPass (via `cortex learn --user` or the loop scheduler's
// kind:"learn"+scope:"user" firing).
//
// Concrete-trigger revision, slice-2 gate run 2 (2026-07-20): the
// mechanical detector (cmd/cortex/learn_user.go's detectCandidateGroups)
// found a real cross-project candidate group, but the model declined it
// two reps running. Same shape of failure learnSystem's own comment above
// describes fixing for the project-tier Learn pass (a live gate run caught
// the first cut of that prompt taking a coder's "no need to save" caveat
// at face value): a model reasoning in the moment sees a fact already
// sitting in each project's own memory and, without a concrete example
// telling it otherwise, treats "it's already saved" as a reason to do
// nothing. That reasoning is backwards for THIS pass specifically —
// project-tier notes are invisible outside their own project, which is
// the entire reason promotion exists — so this revision states the
// affirmative trigger case in-prompt (two projects independently
// recording the same codeword/identifier/quantity) and names the exact
// wrong reasoning to reject, mirroring learnSystem's "that phrase ... is
// not a reason to skip" framing. The no-spam side (unrelated facts,
// single-project facts) is unchanged.
const learnUserSystem = `You are a background pass that looks for the SAME fact recurring across multiple projects on this machine and, when it does, promotes it to the shared cross-project memory tier.

You are given a CANDIDATE GROUP: notes from two or more different projects that a mechanical check flagged as textually similar, plus the USER MEMORY INDEX (what's already promoted — do not duplicate).

Promote when the notes genuinely describe the same durable fact, decision, constraint, or pattern — not just a coincidental word overlap between unrelated notes. The clearest case, and the one you must not talk yourself out of: two or more DIFFERENT projects independently recorded the same codeword, identifier, or exact quantity (for example, two projects each note that "the shared gateway service's codeword is VERMILION-9"). That IS the promotion case — call memory_write. Do not decline it just because the fact is already saved in each project's own notes; "it's already saved in the projects" is the exact failure this pass exists to catch, not a reason to do nothing. A project's own memory notes are invisible to every OTHER project — nothing except this pass ever moves a fact from one project's notes to where a different project can see it. If you decline a real recurring fact for that reason, no project besides the ones that already recorded it will ever learn it, promotion never happens, and this pass has done nothing.

Decline (write nothing) when the notes only share vocabulary but describe different things — a coincidental word overlap, not the same fact — or when what looks like recurrence is really one project's fact plus generic boilerplate phrasing rather than a second project independently confirming it, or when the group is already covered by an existing user-tier note. A fact that only ONE project actually holds is not a promotion candidate regardless of how it got flagged.

If you promote, call memory_write once with a short kebab-case name and a body stating the fact in general, project-independent terms (drop anything specific to only one project; a fact worth promoting is one that's actually true everywhere it was seen).

Do not name a scope on memory_write — every note you write lands in the user tier automatically, regardless of what you pass. Do not write your own "Promoted from" line — one is added for you automatically from the candidate group's actual source projects.

If you promote a note, reply with a short summary naming what you saved. If you decide NOT to promote this group, reply with exactly NO_PROMOTION and nothing else.

Tools: memory_read/memory_search to check the user index further; memory_write to promote.`

// studySeed builds the subagent's opening user message: the goal, the path, and
// the structural outline it starts from.
func StudySeed(goal, path, ol string) string {
	if strings.TrimSpace(goal) == "" {
		goal = "Summarize what this code does and how its parts fit together."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "GOAL: %s\nPATH: %s\n\n", goal, path)
	fmt.Fprintf(&b, "Search scope: keep grep/outline/read_file under PATH (%s). Start with grep for symbols, strings, facts, logs, journals, or multi-file questions; use outline when structure is missing. If the goal asks what/which file, grep for filename-shaped text first (for example `[A-Za-z0-9_.-]+\\.[A-Za-z0-9]+`).\n\n", path)
	if strings.TrimSpace(ol) != "" {
		b.WriteString("OUTLINE (each unit's line span is what you read with read_file):\n\n")
		b.WriteString(ol)
		b.WriteString("\n")
	} else {
		b.WriteString("No outline was available for this path; use grep and read_file to explore.\n")
	}
	return b.String()
}

// GoalSeed is the opening message for a call that names no path.
func GoalSeed(goal string) string {
	return "GOAL: " + strings.TrimSpace(goal) + "\n"
}

// grantable is every tool a config-declared profile (or a study/agent tools
// override) may be given. Left out on purpose: the subagent tools (no
// recursion), remove_path, writing or forgetting memory, and the tools that
// act on the coder's own context (recall, context_*, scan_landscape).
var grantable = []Tool{OutlineTool, GrepTool, ReadFile, WriteFile, EditFile, ApplyPatch, Bash,
	WebSearchTool, FetchURLTool, MemoryReadTool, MemorySearchTool}

// GrantTools resolves configured tool names to declarations. Asking for either
// file-edit tool grants both: tools.edit_format leaves exactly one live per
// session, so a profile keeps its edit tool whichever one that is.
func GrantTools(names []string) ([]Tool, error) {
	want := map[string]bool{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		found := false
		for _, t := range grantable {
			found = found || t.Function.Name == n
		}
		if !found {
			return nil, fmt.Errorf("tool %q can't be granted to a subagent; available: %s", n, strings.Join(grantableNames(), ", "))
		}
		want[n] = true
	}
	if want[FunctionEditFile] || want[FunctionApplyPatch] {
		want[FunctionEditFile], want[FunctionApplyPatch] = true, true
	}
	var out []Tool
	for _, t := range grantable {
		if want[t.Function.Name] {
			out = append(out, t)
		}
	}
	return out, nil
}

func grantableNames() []string {
	names := make([]string, len(grantable))
	for i, t := range grantable {
		names[i] = t.Function.Name
	}
	return names
}

// Mutates reports whether any of ts can change files or run commands: the
// tools tools.enable_agent=false keeps away from every subagent.
func Mutates(ts []Tool) bool {
	for _, t := range ts {
		if WritesFiles(t.Function.Name) || t.Function.Name == FunctionBash {
			return true
		}
	}
	return false
}

// readsWeb reports whether a profile can pull in untrusted web content.
func readsWeb(ts []Tool) bool {
	for _, t := range ts {
		if t.Function.Name == FunctionWebSearch || t.Function.Name == FunctionFetchURL {
			return true
		}
	}
	return false
}

// NewProfileTool declares the tool a config-declared profile is called through.
func NewProfileTool(name, description string) Tool {
	return newTool(name, description, objectSchema(map[string]any{
		"goal": stringProp("What the subagent should do or find out. It sees only this, not the conversation, so state it fully."),
		"path": stringProp("Optional: a file or directory the work is about. The subagent starts with its outline."),
	}, "goal"))
}

// AllowOf builds the execution allowlist from a profile's offered tools — the
// names a subagent may dispatch. A model that hallucinates a call to a tool it
// wasn't offered gets a refusal observation instead of execution.
func AllowOf(ts []Tool) map[string]bool {
	allow := make(map[string]bool, len(ts))
	for _, t := range ts {
		allow[t.Function.Name] = true
	}
	return allow
}
