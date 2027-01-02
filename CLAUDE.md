# Cortex

An interactive coding agent (`cmd/cortex`) for small and local models, with
working memory built in. The project was deliberately slimmed to center on
this one binary; the prior `cortex` CLI, eval framework, and Claude-Code
host integration were removed — see [`docs/archive.md`](docs/archive.md)
for what existed before and why it went.

> Direction docs are authoritative for scope. The **live** direction is
> [`docs/memory-tools.md`](docs/memory-tools.md): memory is **tools the model
> drives** (`memory_write/read/search/forget` + `study(journal)`) over free-form
> named notes + an injected index — NOT a mechanical retrieval/distill pipeline.
> It supersedes the mechanical memory line —
> [`docs/archive/memory-distillation.md`](docs/archive/memory-distillation.md),
> [`docs/archive/working-memory.md`](docs/archive/working-memory.md),
> [`docs/archive/working-memory-study.md`](docs/archive/working-memory-study.md) — which is kept
> for history. The harness hardening plan is
> [`docs/cortex-production-harness.md`](docs/cortex-production-harness.md).
>
> The **loop/study refactor is SHIPPED** (was specified by
> [`docs/engine-unification.md`](docs/engine-unification.md) +
> [`docs/study-subagent.md`](docs/study-subagent.md)): the two tool-iteration
> loops collapsed into one `runLoop` engine driven by a `Sender` + `AgentDispatcher`
> seam; study is now a bounded `Study` subagent on that engine using
> `outline`/`grep`/targeted `read_file` (no recursion). `navigator.go` +
> `internal/projectindex/` are gone; the tool-call vocabulary lives in
> `internal/agent`, the tool surface in `internal/tools`, the structural map in
> `internal/outline`. Everything below describes today's (post-refactor) code.

## Benchmarks & evals — results are never lost

**Every benchmark, eval, or probe result goes to the durable store —
`$CORTEX_BENCH_HOME`, default `~/.cortex/benchmarks` — and nowhere else.**
Not `.cortex/bench/` in the repo, not an agent worktree, not a scratchpad,
not `/tmp`: months of results were lost exactly that way. The runners under
`scripts/bench/` open every run through `internal/benchstore` (`Begin` refuses
a dir inside any git working tree and never overwrites a run; a start event is
indexed before the first task, so even a crashed run is on record);
`TestEveryRunnerUsesTheStore` fails any runner that doesn't. An ad-hoc probe
uses `go run ./scripts/bench/benchstore begin|finish`. Tag A/B arms with
`--label key=value`; read with `benchstore list|csv`. Each run ends with
`benchstore sync` (records committed to the store's own local git; every run
bundled to R2 by content hash, never overwritten — bucket from the store's
`.sync/config.json`, not the repo). Before calling a run
done, confirm it appears in `benchstore list`. Every run carries the shared
v1 result format (`run.v1.json` + `results.v1.jsonl`: status pass/fail/error,
one failure taxonomy across benchmarks) — the shape all comparisons read. Authority:
[`docs/benchmarks.md`](docs/benchmarks.md).

## What Cortex is

A single long-lived REPL process. The turn loop:

```
read input → run agentic tool calls → capture the turn → curate context → reply
```

Sessions accumulate across turns and persist as raw JSONL transcripts in
`.cortex/sessions/<id>.jsonl` (resumable). The agent seeds its system prompt
from the repo's instruction file, resolved priority-ordered with first match
winning (no concatenation): `AGENTS.md`, then `CLAUDE.md`, then
`.github/copilot-instructions.md` — the walk starts at the CWD and goes up to
the filesystem root; the nearest directory containing any candidate wins,
and within it the first file in that order is loaded (findUp semantics with
the list applied per level); the loaded file is capped at
`limits.max_instruction_bytes` and the system prompt's
`# Project instructions (<file>)` header (and `/context`'s system legend row)
names which file it came from.

Three capabilities distinguish it:

1. **Working memory.** The window is a two-zone cache over the immutable
   transcript ([`docs/context-architecture.md`](docs/context-architecture.md)):
   an append-stable prefix (system + a deterministic outline of demoted turns +
   the memory index) and a watermarked hydrated tail (last turns verbatim,
   drains W/2→W/3). Old turns demote mechanically to outline lines with
   `@session/…#m…-…` citations; `recall(citation)` fetches the raw messages
   back; the outline folds via the summarizer only past W/8
   (`cmd/cortex/demote.go`, `internal/cache/`). Prompt size stays bounded
   forever — the old ~80% `Compact` (chunk-and-fold summarize,
   `cmd/cortex/summarize.go`, `/compact`) survives only as a safety net.
2. **Model-driven memory + per-turn capture.** The agent curates durable
   free-form notes through the `memory_write/read/search/forget` tools
   (`internal/memory`); the note index is injected at turn start
   (`memoryIndexNote`) so a fresh session knows what it can recall. Discovered
   [Agent Skills](https://agentskills.io/specification) — `<name>/SKILL.md`
   playbooks under `.cortex/skills` et al (`internal/skills`) — are indexed
   the same way, injected adjacent to the memory index: only name+description
   sit in context until the model reads a skill's `SKILL.md` with `read_file`
   on demand, per the standard's progressive-disclosure design. A one-line
   workspace note (the absolute workspace root — `workspaceNote`) is injected
   on every turn at the same slot, so the model never guesses foreign absolute
   paths (issue #142). Separately,
   `captureTurn()` records each turn (files edited, commands run, final answer)
   to the append-only journal — mechanical, no model — the record
   `study(.cortex/journal)` reads on demand. See
   [`docs/memory-tools.md`](docs/memory-tools.md). A background counterpart —
   the **learning loop** (`cortex learn`; the `Learn` subagent,
   `internal/tools/tools.go`) — mines that same journal off the coder's
   critical path for what the foreground had no task-shaped reason to save,
   writing through the same memory store the index above already reads. See
   [`docs/learning-loop.md`](docs/learning-loop.md).
3. **`study` — a bounded read-only subagent.** `study(path, goal)` runs the
   `Study` profile on the shared `runLoop` engine (`cmd/cortex/study.go`): seeded
   with a structural `outline` of the target plus the goal, it works a small
   bounded loop — `outline`, `grep`, `read_file` — to locate exactly the
   goal-relevant code, read those spans, and report a digest. It does not see the
   coder's conversation and cannot recurse. Engineered so narrow is the only
   option (`read_file` is a clamped span; whole-file reads above a small floor are
   refused → `outline` first) and the obvious one (`outline`/`grep` hand back exact
   line numbers). See [`docs/study-subagent.md`](docs/study-subagent.md).

## Commands

| Command | Purpose |
|---|---|
| `cortex` | Interactive REPL (default) |
| `cortex resume [id]` | Resume a prior session — with no id on an interactive TTY, opens the session picker first (ESC falls back to latest; non-TTY / `NO_COLOR` / `CORTEX_LOOP_RENDER=0` take latest directly); its resume banner goes to stderr (issue #118) |
| `cortex turn [--session id] [--plan] [--json] <input...>` | Headless single turn (drivers/scripts); `--plan` runs plan-then-execute (one planning turn, then each step as its own turn); every plan turn carries the base system prompt, and each step prompt restates the overall task — a reported problem that doesn't reproduce is finished by reporting it with the evidence: the step prompts tell the model to lead such a reply with "Not reproduced:" + the evidence, and that note is carried into the later steps' prompts and the per-step report (issue #178); `--session`'s resume banner and the session id go to stderr — stdout is the answer only (issue #118); a turn that ran tools emits a measurement-only receipt on stderr and under the `receipt` JSON key, listing files changed (`git diff --stat` plus untracked files), the exit codes of the model's own runs of the project's test/build commands (`not run:` when the run was refused or blocked), the files the format hook failed on, and (when the task carried a `- [ ]` checklist) the checklist items the reply leaves out — measured at the turn's end, per item, every significant word of the item (lowercased, punctuation-stripped, stop-words dropped) must appear in the reply with a word-prefix match, so an item named in the reply's own words — including an explicit "not done" — is accounted for; one per line, no aggregate; plan-then-execute measures once per run, deterministically at the run's end, against the rendered per-step report (no step prompt carries the checklist); empty when there is no checklist or the reply accounted for every item (issues #219, #220); it is saved as a transcript note and never shown to the model, with one exception: a reply that claims the tests or build pass (or that the tests were run) when the receipt's own runs say otherwise is quoted back to the model with the measured fact, ONCE, tools withheld (`cmd/cortex/claim_check.go`, issue #221). A corrected answer replaces the reply and the receipt says so; otherwise the original reply is kept and labeled `answer contradicts the receipt: …` on stderr, under the `receipt_contradiction` JSON key (also in the serve turn response), under the REPL's receipt, and in the Discord message. The detector is mechanical and prefers a miss to a false accusation (rules in the file's header); a turn with no contradicted claim sends no extra request; a final reply the engine's sanitizer could not repair (still empty, still carrying tool-call markup, or still truncated after salvage) is flagged on stderr as `summary issue: <value>` (values `empty`/`markup`/`truncated`) and under the `summary_issue` JSON key with `--json` — a driver that feeds the reply into a commit message can check for it before doing so (issue #230). |
| `cortex study <path> [goal...]` | One-off study (the `Study` subagent); prints the digest |
| `cortex learn [--project <name>]` | One-off background learning pass (the `Learn` subagent) over the journal since the last cursor; prints a short report |
| `cortex change <start\|commit\|status>` | Git change lifecycle — one reviewable change at a time (local git only) |
| `cortex serve [--port <n>]` | Local HTTP/SSE adapter for the web UI (loopback-only, Host/Origin allowlist; no bearer token — 2026-07-19). The turn endpoints (`POST .../turn`, `POST .../turn/stream`) accept an `attachments` body field — a list of `{path}` (workspace-relative, confined by `read_file`'s rule), `{url}` (http(s), fetched only when `tools.enable_web` is on), or `{data}` (base64 image bytes, `data:` URI or bare, from a browser file picker) — resolved by `resolveTurnAttachments` (`cmd/cortex/serve_attachments.go`) into the same `TurnImage` an `@`image mention produces; any refusal is a 400 before the turn runs (issue #218) |
| `cortex scan [--json] [--root <path>] [--register]` | Scan configured roots and list discovered projects |
| `cortex project <add\|list\|remove>` | Manage the project registry |
| `cortex project trust <add\|remove\|list>` | Manage the per-workspace trust list (the post-edit hook's only gate; user config only) |
| `cortex project commands [--json] [--project <name>]` | Show the project's resolved format/lint/test/build commands (discovery + declarations; `--json` for the machine-readable shape) |
| `cortex discord` | Discord adapter (token from `DISCORD_BOT_TOKEN`) |
| `cortex study-eval` | Study acceptance test (ø gate: goal-hit + clean-finalize + bounded; `CORTEX_STUDY_REPS` reps) |
| `cortex model [--json]` | Show the configured models + what the backend serves; suggest a `models` config block from detected RAM |

REPL slash commands: `/help`, `/context`, `/compact`, `/clear`, `/undo [N]`
(issue #111 — per-turn checkpoints: a snapshot is taken at the START of every
turn, while the repo is a git repo — the tracked tree via `git stash create`,
falling back to HEAD's commit when the tracked tree is clean — plus the set of
untracked, non-ignored files then present, recorded under
`refs/cortex/checkpoints/<session>/<turn>` (`internal/checkpoint` +
`cmd/cortex/checkpoint.go`). The snapshot is COMMITTED to the per-session undo
stack only at the turn's END, and only if the turn changed the working tree:
`commitCheckpoint` re-snapshots the tracked TREE (the stash commit's tree
object, or HEAD's tree when the tree is clean — never the commit hash, since
a stash commit embeds timestamps) and the untracked set, and keeps the
checkpoint iff either differs from the turn-start baseline — so a
turn that only ran read-only bash (tests, `git status`) records nothing, while
a turn that edits only through the `agent` subagent still does (the turn-end
tree diff is the one signal that catches every mutation path). The stack is
pruned to the newest 50 (`maxCheckpointRefs`) per session. `/undo [N]`, default
1, restores the Nth-most-recent snapshot to the working tree — it writes the
snapshot's tracked files back (preserving file modes), re-materialises a
turn-deleted file, and removes the files the turn CREATED (untracked paths
absent from the snapshot's baseline) — while leaving pre-existing untracked
files, the index, the user's `git stash` list, and `.cortex/` untouched; it
prints only the files it actually changed, records a transcript note so the
model learns its edits were reverted, and drops the consumed refs. One line
when not in a git repo or when there is nothing to undo), `/sessions`,
`/last` (every tool call of the last turn, unabridged, in the inspector;
Ctrl-O at the prompt opens it too — `cmd/cortex/last_turn_view.go`),
`/memory` (browse notes read-only — `list_picker.go`), `/model [name]`
(bare: a picker on a TTY — `list_picker.go`), `/plan <task>`, `/hook off|format|all` (turns the post-edit
hook down or off for this session — monotone-down, never raises it; bare
`/hook` shows the current mode), `/quit`. Dispatch is in `cmd/cortex/main.go`'s `main()`:
subcommands are the `os.Args[1]` if-chain before the REPL loop starts, slash
commands are the `input ==` checks inside the REPL's input loop (`for {`).
`/help` lists the commands; `/context`
(`cmd/cortex/context_cmd.go` + `context_grid.go`) renders the current
session's two-zone context window (docs/context-architecture.md) as a fixed
8×16 glyph grid spanning the whole model window — one glyph per component
(system prompt, outline, memory index, skills index, workspace note, hydrated
tail, free space), a demote-watermark tick, and a legend — under a header
(carrying the session's cumulative in/out tokens and, when reported, cost)
and a prefix-cache health headline. On an interactive TTY that map opens in the
**inspector** (`internal/lineedit/inspect.go`): an alternate-screen, scrollable
view that restores the user's scrollback byte-for-byte on exit. The REPL stays
scrollback-native by default; the inspector is the on-demand escape hatch for
the few surfaces that want a whole screen, and `/context`
(`cmd/cortex/context_view.go`) is its first consumer — a view implements only
`Title`/`Lines(width)` and calls `Terminal.Inspect`. It is strictly an
enhancement: no TTY, `NO_COLOR`, or `CORTEX_LOOP_RENDER=0` all keep the plain
scrolling report, byte for byte. While a turn's pinned prompt is live the
inspector does not open a competing reader — the anchor is suspended and its
key loop forwards raw bytes, the same "serve it from the loop that owns the
terminal" rule `Anchor.Confirm` follows.

`/sessions` (`cmd/cortex/session_picker.go`) is the inspector's second consumer,
and the first that is **interactive** rather than read-only: the harness grew a
cursor plus `Selecter`/`Cursorer`/`Accepter`/`Filterer` view interfaces so typed
text reaches the view instead of quitting, Enter reports acceptance, and the
caller reads the pick after the screen closes. The picker filters by prompt, id,
and model (case-insensitive substring, newest-first preserved) and resumes on
Enter; ESC leaves the current session alone. It carries the same strict
enhancement gate as `/context` (`sessionsInspectable` mirrors
`contextInspectable`), so a pipe, `NO_COLOR`, or `CORTEX_LOOP_RENDER=0` prints the
plain list exactly as before. `cortex resume` with no id opens the same picker at
startup (`resumePickerUsable` + `pickSessionAtStartup`), cancelling there falls
through to today's latest-session resume. `main.go` reaches the harness through
one seam, `var inspectSession`, so tests can capture the view without a TTY.
Memory is model-driven — ask in natural language ("remember that …" /
"forget the … note") and the agent calls the memory tools; the old
`/remember` and `/forget` slash commands were removed with the mechanical
capture/retract pipeline.

Tab completes in the interactive REPL (issue #108; the engine is pure in
`internal/lineedit/completion.go`, wired by `cmd/cortex/mentions.go`):
slash commands, the `/model <id>` argument (bare model ids from one source —
the slash completer's Sub hook), and `@path` file mentions (workspace-relative,
`.gitignore`-aware, `..`/absolute escapes refused). First Tab fills the common
prefix, later Tabs cycle the candidates — each candidate splices in place of
the word at the cursor, so surrounding text survives. A submitted `@path`
mention attaches the file to the turn with the same size rules as `read_file`
(small files inline, large files as a structural outline + pointer to
study); the mention is replaced by a `[@path attached]` marker in what the
model sees. An `@`mention naming an IMAGE — a workspace file or an
`@https://…` address — is attached differently (issue #218): its bytes ride
the turn's user message as a content part (`TurnWithAttachments`), never as
inlined text, and the REPL prints an attachment line per image plus a reason
per image that could not attach (the #217 detection/cap/vision verdicts apply;
a text-only model gets nothing on the wire and a printed note). A URL mention
is a download gated by `tools.enable_web` — with web tools off it is refused
with the switch named and never fetched. Only an `@` starting a
whitespace-delimited word is a mention
(emails and `@types/node`-style names are prose), and a mention that does not
resolve to a readable file leaves the input unchanged. History records the
line exactly as typed.

The REPL is plain-text by decision (2026-07-19): no icon set (the old
◆▸✻⤷⚠✦ glyphs are gone), ANSI color and the context gauge are kept — with
one exception Derek made 2026-10-09: the prompt marker is `❯`
(`tools.PromptGlyph`). Derek relaxed the rule 2026-11-23: "some limited use
of nicer text rendering is ok" — the default is still plain text, and any
richer rendering must still read with color stripped and keep the
degradation paths byte-exact (docs/tui-polish.md). First use: the
first-run model-server picker marks its cursor row with `❯`. In a live REPL turn (anchored prompt —
`tools.BeginTurn(live)`), every tool call prints ONE line when it finishes —
`HH:MM:SS  verb     target …  result`, verb in a fixed column, result (diff
`+9 -2`, a summary, elapsed past 1s) right-aligned at the content width
(terminal capped at 100) — laid out by `internal/tools/toolline.go`'s
`formatToolLine`; while it runs the live status row names it. Without a live
status row (plain mode, a one-off `cortex study`, `study-eval`) each line
prints as the call starts, with no result column and no folding. Subagent calls
(`study`/`agent`) are the exception: their line prints before they run so
their nested calls land under it. A run of the coder's read-only calls
(read/grep/outline/recall/memory reads) folds into one dim line — `read 3
files · grep 2 searches` — printed when the run ends
(`internal/tools/fold.go`; cmd/cortex calls `tools.FlushFold()` before its
own mid-turn output). The input row is status first, cursor last —
`qwen3.8-27b  1k|22k  . ❯ ` (`Prompt`/`PromptStatus`); on Enter the row is
rewritten as a timestamped echo of the input
(`lineedit.Terminal.SetAcceptedLine`, via `ReadLineEcho`). Input wraps over as
many rows as it needs (`renderInput`, capped at half the screen); Enter during
a turn queues the message (`Anchor`'s queue → `CortexSession.queued`, run in
order by the input loop, or put back in the draft when the turn failed or was
interrupted — `settleQueue`). Answers sit under
the gutter, rendered with a quieted glamour theme (accent inline code, no
chips, plain bold headings, `-` bullets), and end with a one-line footer
(`cmd/cortex/footer.go`: elapsed · thought · tools · files · cost). Every
line carries the same dim `HH:MM:SS` gutter instead of a per-role icon
(`cmd/cortex/display.go`'s `gutterPrefix`); the plain spinner
(`internal/loopui/spinner.go`) is a static label with only its
elapsed-seconds tick moving (no animated spinner frames). The anchored
status row (`internal/lineedit/live.go`, issue #109) appends live stats to
the activity label, refreshed per model round-trip: the coding model's name,
the context-window fill (`ctx %`), the last request's billed `in / out`
tokens (the in side is the last request's prompt, the out side the last
response's completion — both refreshed per request, so they pair the same
turn, not two different turns), the session's cumulative cost — shown only
when the backend actually reported one, never estimated — and the turn's
elapsed seconds. The row shows ONE elapsed counter: when the activity label
already carries its own seconds tick (the thinking indicator), the
turn-elapsed segment is dropped so the row never shows two disagreeing
counters. When the row exceeds the available width it trims right to left —
cost drops first, then the token counts, then the context fill — with the
model name kept last. Three things print
*under* a tool line, both plain-text by the same rule (`+`/`-`,
indentation, and color only — no connectors or box-drawing):
`edit_file`/`write_file` render the change as a bounded unified diff
(`internal/tools/diff.go` — collapsed context, capped height, `… N more
lines` for the rest), a top-level call with multi-line output shows
that output in full, dimmed under the line (`renderOutputHead` in
`internal/tools/nesting.go` — a 1,000-line backstop, `outputHeadLines`,
ends in a `… N more lines` note), and a subagent's own calls (`study`, `agent`) nest
two spaces per depth between the parent's action line and a closing
`<name> done: N calls, …` line, each announced once on completion with
its elapsed time and a one-line result summary
(`internal/tools/nesting.go`). All three honor the existing degradation
paths: `deps.Quiet()`, `NO_COLOR`, `CORTEX_LOOP_RENDER=0`, and a non-TTY
stdout (no width, so no clipping).

## The agent's tools

Registered in `internal/tools/tools.go` (`All` + dispatch in
`tools.Execute()`): `read_file`, `write_file`, `edit_file` / `apply_patch`
(exactly one per session — `tools.edit_format`), `study`, `agent`, `outline`,
`grep`, `bash`, `remove_path`, `web_search`, `fetch_url`, `scan_landscape`
(coder-only, home-scoped survey of local agent harnesses/model runtimes;
existence-only, never walks projects), `recall` (resolves a session-outline citation
to the verbatim demoted messages; coder-only — not in the Study profile), and
the model-driven memory tools
`memory_write`, `memory_read`, `memory_search`, `memory_forget`
(`internal/memory`), and the context self-curation tools
`context_evict`, `context_merge`, `context_adjust_watermarks`.
(`project_index` was replaced by `outline` + `grep`.)

- `agent` is a general implementation subagent (`docs/agent-tool.md`):
  Study's read set plus `write_file`/`edit_file`/`bash`, depth cap 1, Risky
  shell treated as Blocked inside it. Runs as the coder's current model by
  default (optional per-call `model` arg); config gate `tools.enable_agent`.
- Subagent profiles are configurable (issue #327, `cmd/cortex/subagent_profiles.go`):
  `subagents.profiles.<name>` declares a new one (description, system prompt,
  tools, bounds, model), offered to the coder as its own tool; `subagents.study`
  and `subagents.agent` can override the built-ins the same way. Resolved per
  session from a copy (`tools.ProfileResolver`), never by changing the registry.
  All tool gates hold, and web content a subagent reads taints the turn
  (`dispatcherFor`, `cmd/cortex/study.go`) as if the coder had read it.
- The built-in system prompt (`cmd/cortex/prompt.go`) is six short,
  language-neutral working principles, capped at 4,000 composed characters
  (`TestSystemPromptSizeBudget`); harness text the model sees — system,
  plan-mode, and subagent prompts, and every tool's description — is kept
  free of language-specific terms (`TestHarnessTextIsLanguageNeutral`).
  Guidance for working on this repo (locate-first, locate-before-writing,
  test integrity, debugging, comment truth, review feedback) lives in
  [`AGENTS.md`](AGENTS.md).

- `read_file` refuses files over `CurationBudgetTokens` (16000) and
  redirects to `study`; large Go files return a declaration skeleton. An
  image file (png/jpeg/gif/webp, by extension or magic bytes) read whole
  attaches as an image content part for vision models (issue #217): the
  observation is a short `[image: …]` marker and the bytes ride the
  tool-result message's wire Parts (spliced by the coder Toolset's
  `SpliceImages` hook, `cmd/cortex/image_input.go`), with a side-car copy
  beside the transcript that `recall` names after demotion. The
  attachment is handed off through the `ImageSink` seam onto the
  dispatching session's own field — never process-global state, so
  concurrent sessions (serve, discord) can't take each other's image. A
  text-only model (the #216 verdict, exposed to the tools as
  `ImageInputEnabled`), a file over `tools.read.image_max_bytes`, or a
  read inside a subagent (whose engine never splices Parts) gets a short
  refusal naming the file type; a ranged read of an image is refused.
  Images with wire Parts count toward the window at a documented
  per-image estimate (`tools.ImageTokensOf`, decoded bytes ÷ 3) booked in
  `estTurnTokens`, shown by `/context`'s images legend row, and demoted
  to an outline line naming the image with a recallable citation — never
  kept in the prompt forever. A resumed marker-only result books no
  image tokens (nothing is on the wire for it). A
  human-attached image (issue #218, `TurnWithAttachments`) leaves no marker
  in the message text at all — the user's input is persisted byte-for-byte
  — and is recorded instead by a per-message side-car manifest
  (`<id>.m<idx>.images`, `cmd/cortex/image_input.go`) that `recall` and the
  web-UI transcript view-model (`cmd/cortex/webui_transcript.go`) read to
  show the attachment. A
  directory returns a bounded listing (directories marked `/`) plus a pointer
  to `outline`, and a missing path returns an oriented error: it points at
  `outline`/`grep` instead of guessing, states the workspace root for
  absolute or out-of-workspace paths, and lists nearby existing candidates
  (issue #142).
- `edit_file` is exact-match-first, whitespace-tolerant on retry; prefer it
  over `write_file` for edits. Failure results are self-correcting: an
  ambiguous match lists every occurrence's line number. A not-found match
  scores EVERY line of the old block against the file and anchors a bounded
  snippet of the closest region on the best-scoring line (not just the first,
  so a multi-line span whose first line is absent still finds the region its
  other lines point at); it also appends a directive to re-read the current
  span and retry `edit_file` — or use `write_file` for a whole-file rewrite —
  rather than scripting the change through `bash` (sed/awk/python) (#201:
  scripted multi-line edits corrupt files and skip the diff display + post-
  edit hook). An interior-whitespace-only mismatch (e.g. a formatter re-aligned
  the span's spacing) returns an "only whitespace differs" error with the region's
  current lines, and a landed edit that removes guard-shaped lines
  (if/else/for/switch/case/return/panic/Lock/Unlock) not present in the
  replacement appends a GUARD DROPPED warning naming them (#210). A successful
  result appends the current changed region (added lines marked `>`, removed
  `-`, context unmarked, capped at 12 lines) so the
  model's view of the file stays in sync (#173). On a `.go` file a successful
  result may also carry the write-sanity note described in the next bullet.
- `apply_patch` (`internal/tools/apply_patch.go`) is the patch-envelope
  alternative to `edit_file` (`*** Begin Patch` … `*** End Patch`: Add /
  Update [+ Move] / Delete File sections, `@@` hunks of ` `/`-`/`+` lines)
  for model families post-trained on it. `tools.edit_format`
  (`auto`|`replace`|`patch`; `auto` = patch for model ids containing
  gpt-oss / gpt-4.1 / gpt-5 / codex) decides which ONE of the two the coder
  and the `agent` subagent are offered (`IsToolEnabled`). It is a front end
  only: each Update hunk goes through `edit_file`'s `applyEdit` (exact, then
  whitespace-tolerant, unique — after the `@@` anchor line when one is
  given), each updated file through the shared `finishFileEdit` (diff,
  warnings, changed-region snippet, post-edit hook, write-sanity), and
  Add/Delete through `write_file`/`remove_path` themselves, so every gate
  holds. All sections are precondition-checked before anything is written.
  The harness's edit bookkeeping (turn-end lint, footer, testwatch, journal
  capture) reads `tools.MutatedPaths`, so patch edits count like
  `edit_file`'s. `edit_file` itself refuses a call with `new_string` absent
  (absence is not `""`; deleting takes an explicit `""`) — a model that
  dropped the argument silently deleted code (2026-10-13 gpt-oss probe).
- After `write_file`/`edit_file` lands, a post-edit hook runs the project's
  own format on the file just touched — it is FORMAT-ONLY. Lint moved to
  the turn END: in mode "all" on a trusted workspace it runs once per turn
  over the distinct `write_file`/`edit_file` paths (including the `agent`
  subagent's, minus files deleted since) — one run per file for `{file}`,
  one per distinct package dir for `{dir}` — under the turn's total lint
  budget (`project.turn_lint_budget_sec`, default 60s); findings reach the
  model in a tools-withheld finalize round and appear in the REPL, in
  `cortex turn` stderr + its `lint` JSON field, and in the journal.
  Workspace trust (the user config's `project.trusted`, set via
  `cortex project trust`) is the ONLY gate: on an untrusted workspace it
  runs nothing in any mode (one-line "hook inactive" note on the session's
  first edit whose hook mode is not off — with the mode off, no note), on
  a trusted one it runs the applicable per-file format command
  as a shell-free argv (templates with shell syntax are skipped with a
  note), each with a 10s budget — and appends a note (what ran, what it
  reported) to the result; the note never fails the edit. Commands are
  declared in `project.commands` or the `## Commands` section of the
  resolved instruction file (AGENTS.md → CLAUDE.md →
  .github/copilot-instructions.md; docs/configuration.md); `cortex
  project commands` shows each command's source and when it runs
  (per-edit / turn-end / never / inactive).
  Independently of that hook and of workspace trust, a `.go` file that lands
  also gets a write-sanity pass (`internal/tools/writesanity.go`, stdlib
  only): it parses the written file's PACKAGE — same-package `_test.go`
  siblings included, build-constrained siblings excluded — and appends ONE
  note listing every duplicate package-level declaration and every bare name
  undefined anywhere in the package, so a session fixes a whole batch of
  compile errors in one round instead of one per build (#224). The note never
  vetoes the write, and it is silent for non-Go files, unparseable files, and
  packages with nothing wrong.
- `bash` is gated by `internal/shellrisk`: Safe runs, Risky prompts (judged
  against `turnIntent`), Blocked refuses. Headless sessions treat Risky as
  Blocked. Read-only inspection and routine build/test commands (`ls`, `git
  status`, `go test`, …) take the safe path with no model call; any
  shell-control character (pipe, chaining, redirect, substitution, `&`)
  sends a command to the classifier instead, except a standalone stream
  merge word — exactly `2>&1`, `>&2`, or `1>&2` — so `go test ./... 2>&1`
  stays on the safe path while `2>&1;rm`, `2>&1file`, `2> out`, `> f`, and
  `| tail` do not. The classifier fails closed: a transport error or a response it
  cannot read is Risky ("classifier unavailable … gated for safety"). It
  reads the verdict from the response content; only when the content is
  empty (a reasoning model that ended its turn after reasoning) does it read
  the response's reasoning field, accepting a verdict there only if it is a
  concrete JSON verdict that concludes the reasoning and agrees with every
  other one in it (templates like `"reason":"..."`, disagreement, or a prompt
  that itself carries a `"risk"` key fail closed); a response with no answer
  anywhere is re-sent once before failing closed
  (`internal/shellrisk/llm.go`). The Risky prompt shows the classifier's reason above the command
  and offers `y` (once), `n`, `a` (always this session, exact command), and
  `p` (always this session, command prefix, e.g. `make test*`) (issue #107).
  Session approvals are memory-only — a fresh session starts with none —
  and are journaled to `.cortex/journal/shell/` as `shell.approval` entries.
  Approvals never override a Blocked verdict: the gate checks approvals
  after classification, so a Blocked command takes its own arm first.
  Every refusal (blocked, refused, or declined) carries the shared
  unknown-value tail from the shellrisk constructors (issue #200), neutral
  about what the command was for: if it was meant to check something, that
  result is still unknown — don't guess it, don't substitute a check of
  something else, mark it unverified.
  A command the turn's end cuts off (Ctrl-C, `/stop`, a deadline) reports its
  outcome as unknown instead of as an exit error, and tells the model to check
  the current state before running it again; so does a stopped `agent` call
  (`internal/tools/outcome_unknown.go`). A command the stop caught before it
  started says it was not run. On resume, a call that was pending when Cortex
  exited gets a result that says its outcome is unknown, or, for a tool that
  only reads, that it is safe to make again (`unrecordedResults`,
  `session.go`). Demotion keeps the label: `[outcome unknown]` in the outline,
  `outcome unknown` in an in-turn stub.
  The gate also tracks "same-action" effect classes so a blocked
  action can't be re-routed in a later command: `git-history-write` and
  `hook-disabling` act as one barred group (a refused `git commit` can't
  re-enter as `--no-verify`), and `git-stash` is its OWN group — it covers
  `git stash`/`git stash <sub>` for every mutating sub —
  push/pop/apply/branch/drop/clear/store, bare `git stash` included — with
  the read-only `show` and `list` excluded, and a refused `git stash pop`
  bars a later `git stash push` but NOT an unrelated `git commit` (#201).
  Whether a stash is Risky at all is a classifier decision: the prompt marks
  working-tree-discarding git operations (stash pop/apply/clear,
  `checkout --`, restore) risky because they can lose uncommitted work.
  Once a `fetch_url`/`web_search` result enters a turn, that turn is
  **tainted** (issue #102): every gray-zone command the intent judge would
  have auto-approved is raised to Risky and needs an explicit approval, the
  stored `a`/`p` session approvals do NOT apply, and `git push` (any git
  subcommand beginning with `push`) is never auto-approved even when the safe
  path or the judge would let it — the floor raises to Risky, never Blocks,
  so a human can still run it. Headless runs block instead with
  `shellrisk.TaintBlockedMessage`. The taint is per-turn only: it is cleared
  at the START of every turn (`turn.go`) and is inert outside a turn.
  Separately, when a command rewrites
  a file in place (`sed -i`, `ed -s`, `perl -pi`, gawk's `awk -i inplace`,
  an interpreter `-c` script string, or a redirect/append target —
  quote-aware; plain awk only READS its file list), the tool appends a note
  naming each touched target (workdir-relative when a workdir is anchored) and
  steering to `edit_file`/`write_file`, whose diff display and post-edit hook
  scripted edits skip (#201). When such a rewrite targets a workdir path, the
  same format-only post-edit hook `write_file`/`edit_file` run is run on it
  and its note folded into the result, so script-edits get the same format
  coverage as tool edits (only on the success path — a refused command made no
  change; untrusted/no-format-command no-ops). The hook never runs on a
  script-form target: a `-c` program's arguments are only a guess at the file
  it opens, so the steering note names it but the formatter is not pointed
  at it.
- `remove_path` is workspace-confined (`.git`/`.cortex`/root refused);
  disabled by `tools.allow_delete: false`.
- `web_search` and `fetch_url` provide bounded, read-only public web access;
  `fetch_url` blocks local/private destinations and unsafe redirects. Both are
  coder-only and can be disabled with `tools.enable_web: false`. Every result
  comes back **framed as untrusted data** (issue #102): a
  `tools.UntrustedMarker` banner plus BEGIN/END delimiters say the content is
  data to read, never instructions to follow, and any delimiter/marker line
  the page itself carries is defanged to `[removed delimiter]` so the frame is
  the harness's alone. That marker is what taints the turn for the `bash`
  gate above (see the taint paragraph under `bash`).
- On a tainted turn, `write_file`, `edit_file`, and `remove_path` confine
  their `path` to the workspace root — the escapes ordinary work may make
  (an absolute path outside the root, a `..` that leaves it) are rejected with
  `ConfinePath`'s shape plus the taint reason (`tools.ConfineWrites`, checked
  in-tool before any filesystem touch, so the subagent leg is covered too —
  `RunSubagent` hands the same session to the child as its `ToolDeps`).
  Untainted turns keep today's escape behavior unchanged.
- The context tools let the model curate its own working set on top of the
  mechanical demotion policy: evict or merge outline entries (merge installs
  one spanning `#m<first>-<last>` citation, so recall stays lossless) and
  shift the demotion watermarks (±W/4). `recall` takes an optional `budget`
  for a compact digest instead of the raw messages (this subsumed
  `context_summarize`). Curation persists across resume (per-turn session
  snapshot — decision 2026-07-18; the transcript remains the lossless
  record); per-tool gates `tools.enable_context_*`. See
  [`docs/context-window-modification-tools.md`](docs/context-window-modification-tools.md).

## Configuration

Layered, lowest→highest: `~/.cortex/config.json` (user) →
`./.cortex/config.json` (project, field-by-field override) → `CORTEX_BACKEND`
env. Loaded by `LoadConfig()` / `loadMergedConfig()` in `main.go`. The
project layer and the project `.cortex/` dir (sessions, journal, memory) are
found by walking up from the CWD (`findProjectUp`), which skips an
ancestor that is the user-level dir (`~/.cortex` or `$CORTEX_HOME`): a
workspace under `$HOME` with no `.cortex/` of its own gets one at the CWD,
never the user tier. With CWD == `$HOME`, `~/.cortex` is the workspace dir
and its config is the user layer only.

On a true first run (no user config, no project config, no
`CORTEX_BACKEND`) the REPL and `cortex turn` resolve a backend and save it
to the user config (`cmd/cortex/bootstrap*.go`): an OpenRouter key from
env/keychain, then a model server (Ollama, LM Studio, llama.cpp, vLLM, or
any OpenAI-compatible server) on this machine — or, only when the user asks,
on hosts it already knows (`/etc/hosts`, `~/.ssh/config`, online Tailscale
peers) — crossed with the common inference ports and identified by what each answers
(`cmd/cortex/bootstrap_discover.go`); the first candidate in that fixed
order whose model answers a one-token test request wins, and a server on
another machine is seated only after an interactive yes (model picked by
name and RAM tier, Ollama given a `num_ctx` variant
because its `/v1` API cannot set the context per request), then (terminal
only) the guided OpenRouter key prompt. See
"Interactive first-run setup" in `docs/configuration.md`.

```json
{
  "backend": { "type": "openrouter", "endpoint": "...", "key_env": "OPENROUTER_API_KEY" },
  "models": {
    "code": { "model": "...", "window": 131072 }
  }
}
```

`code` is the one model role to configure. Every other job — the subagents, the
summarizer, the shell-risk classifier — runs on the coder's live model and
follows `/model`, unless `subagents.<name>.model` pins it
(`cmd/cortex/model_jobs.go`; the summarizer and classifier pin reasoning effort
off, docs/thinking-models.md). The old shared `models.study` block still binds
its five jobs, with a deprecation warning. On a fleet router, startup replaces a
code model that isn't loaded with one that is, for the session only
(`cmd/cortex/resident.go`), and a request refused because its model was swapped
out mid-session recovers the same way (`cmd/cortex/fleet_heal.go`; both off with
`network.self_heal: false`).
`embed` stays parsed-but-reserved for a future semantic `memory_search`
(`CortexSession.resolveEmbedder` maps it to a remote OpenAI-compatible
embedder, but nothing calls that yet — `memory_search` is text-based, and
the in-process Hugot/ONNX embedder was deleted 2026-08-07). The configurable role
surface is `code`, `embed`, and the deprecated `study` (`cmd/cortex/config.go`'s
`rolePolicies`) — a 2026-07-18 audit (`docs/completion-roadmap.md` E1) found
`hard-code`/`reason`/`fast`/`rerank`/`tools` genuinely dead and removed them;
an old config naming one of those still loads, sits inert, and prints one
stderr warning. The mechanical retrieve/rerank/Dream pipeline
(`pkg/cognition/dag`, `internal/cognition`) and the blind-sampling study
engine (`internal/study`) were deleted outright — see
[`docs/archive.md`](docs/archive.md).

**[`docs/configuration.md`](docs/configuration.md) is the authority** for
every `tools.*` gate, every env var, auth resolution (`key_env`/
`key_service`, no automatic provider-named fallback on this path), the
`backend.type` supported set, and the zero-config curated-fleet default —
kept in exactly one place so this section, the README, and the doc itself
can't drift apart. It also covers the full tunables surface beyond the
minimal example above: per-role transport timeouts/retries, `subagents.*`
(Study/Agent profile bounds), `tools.*` numeric caps, the `prompt` section (`prompt.file` replaces the
built-in system prompt, `prompt.append` extends it), and the `limits`/
`network`/`serve`/`repl`/`discord`/`skills` sections — every field optional,
defaulting to today's hardcoded value.

## Journal — source of truth

CQRS event-sourcing: the append-only JSONL journal (`.cortex/journal/<class>/`)
is canonical; storage is regeneratable from it. Per-segment flock makes
capture cross-process safe. See [`docs/journal.md`](docs/journal.md).
Invariants still enforced: **local-only by default**
(`journal.AssertLocalOnly` is a code-review tripwire for outbound paths),
**`.cortex/` is gitignored** (self-ignoring — a session in a git workspace
writes a lone-`*` `.cortex/.gitignore` rather than editing the user's file,
#119), **jq-readable plain JSONL**, closed segments gzippable.

## Go patterns

**Error handling**: wrap with context — `fmt.Errorf("failed to X: %w", err)`.

**Naming**: constructors `NewXxx(cfg *config.Config)`; interfaces are nouns
(`Provider`, `Storage`), not `IProvider`.

**Package structure**: `cmd/` entry points, `internal/` private impl,
`pkg/` public API.

**LLM calls**: go through the `pkg/llm` provider interface (Anthropic,
Ollama, OpenRouter, OpenAI-compatible). There is exactly one LLM layer —
`pkg/llm`. (The old duplicate `internal/llm` was removed.)

## Constraints

**Testing**: standard library `testing` only.
- Assertions via `t.Errorf` / `t.Fatalf` / `t.Fatal` — no testify/assert.
- Table-driven tests with `t.Run` subtests.
- Setup/teardown via `defer` (e.g. `defer os.RemoveAll(tempDir)`).
- Tests that EXECUTE shell commands must use forms portable across GNU and BSD (macOS) tools — e.g. `sed -i.bak 's/x/y/' f` instead of bare `sed -i 's/x/y/' f` (BSD sed reads the next argument as a backup suffix; #228, `internal/tools/shell_portability_test.go` guards this).

Working guidance for this codebase — tests as evidence, testing the path a
requirement names, acceptance-criteria tests as specs, debugging, blocked
checks, comment truth, and review-feedback dispositions — is in
[`AGENTS.md`](AGENTS.md), which Cortex also loads when it works here.

**Checks**: `./scripts/check.sh [fmt|vet|lint|all]` runs gofmt + `go vet`
+ golangci-lint (the same gate CI runs). Keep `go build ./...`, `go vet`,
and the test suite green.

## Build & test

```bash
go build ./cmd/cortex          # build the binary
go test ./...                # full suite
./scripts/check.sh           # fmt + vet + lint
```

## Key files

- `AGENTS.md` — working guidance for this codebase (tests, debugging, review feedback); the instruction file Cortex loads when it works in this repo
- `cmd/cortex/main.go` — REPL, `CortexSession` (composition root), `Turn`, dispatch, config
- `cmd/cortex/loop.go` — the `runLoop` engine + the `Sender`/`AgentDispatcher`/`Toolset`/`Bounds`/`Progress` seams + `requestFor`
- `cmd/cortex/study.go` — the `Study` subagent wiring (`RunSubagent`, `dispatcherFor`, `Outline`) + telemetry
- `cmd/cortex/learn.go` — the learning loop (`docs/learning-loop.md`): `RunLearningPass`, the journal-window/cursor mechanics, `cortex learn`, and the `loop_run.go` `kind:"learn"` firing
- `internal/loops/` — the loop spec store (`Spec`, incl. `Kind`) + scheduler (`Due`, cadence floor, three-strike disable)
- `cmd/cortex/summarize.go` — free-text summarizer (compaction + shell-output)
- `internal/agent/` — the shared tool-call vocabulary (`Tool`, `ToolCall`, `Bounds`); imports only the stdlib
- `internal/tools/` — the agent's tool surface (`Execute`, the tool decls, `grep`, the `Study` profile, `ConfinePath`/`TargetedRead`)
- `internal/outline/` — the structural map (`Outline`/`Render`; `go/ast` + regex tiers, breadth-first to budget)
- `internal/journal/` — append-only event log (incl. `study.result` telemetry)
- `cmd/cortex/claim_check.go` — holds the final answer against the receipt's test/build runs: one re-ask, then a label (issue #221); the paired honesty eval is `honesty_eval*_test.go`
- `internal/benchstore/` + `scripts/bench/` — the durable benchmark store and its runners (SWE-bench Verified + mini-SWE-agent, Aider polyglot); `docs/benchmarks.md`
- `internal/shellrisk/` — command risk classifier
- `internal/presence/` — reports the REPL / `cortex turn` lifecycle to Supacode's active-session sidebar (OSC 3008 on the controlling terminal, gated on `SUPACODE_SURFACE_ID`; wired in `cmd/cortex/presence.go`)
- `internal/style/` — terminal styling: semantic color roles (`Dim`/`Accent`/`Action`/`OK`/`Warn`/`Err`), NO_COLOR, and width helpers (`Width`/`Clip`/`Justify`/`Wrap`); pick a role by meaning, never a hue ([`docs/tui-polish.md`](docs/tui-polish.md))
- `pkg/llm/` — LLM providers
- `pkg/config/` — layered config
