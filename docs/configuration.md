# Configuration

The one page for configuring `cortex`: where config lives, what a minimal
setup looks like, what the zero-config default does, every `tools.*` gate
and numeric cap, every `models.<role>`/`subagents`/`limits`/`network`/
`serve`/`repl`/`discord`/`skills`/`project` field, and every environment
variable that
changes behavior. Everything below is verified against `cmd/cortex/config.go` and
the code that reads each setting — no aspirational fields. Every field on
this page is optional; a config that never mentions a section behaves
byte-identically to today's hardcoded value.

This describes the config `cmd/cortex` itself reads (the layered
`~/.cortex/config.json` → project `.cortex/config.json` → `CORTEX_BACKEND`
chain). `pkg/config` is a separate, mostly-dormant tree used by a few other
importers (`internal/capture`, `internal/storage`); it is not what the REPL,
`turn`, `study`, or `serve` read.

## File locations and precedence

1. `~/.cortex/config.json` (or `$CORTEX_HOME/config.json` when `CORTEX_HOME`
   is set) — user defaults.
2. The nearest `.cortex/config.json` found by walking up from the current
   directory — project overrides. The walk never picks the user-level
   directory from an ancestor: `~/.cortex` and `$CORTEX_HOME` are skipped,
   so a workspace under `$HOME` without its own `.cortex/` has no project
   layer (and the user config is never loaded twice). With the CWD equal to
   `$HOME` itself, `~/.cortex/config.json` is the user layer only.
3. `CORTEX_BACKEND` (env) — supplies `backend.endpoint` only when neither
   config file set one.

The same walk picks the project's `.cortex/` directory (sessions, journal,
memory notes, history): the nearest `.cortex/` from the CWD upward, skipping
an ancestor that is the user-level directory (`~/.cortex`, or
`$CORTEX_HOME`). When there is none, the workspace root is the CWD and its
`.cortex/` is created there on first write — so a fresh repo under `$HOME`
gets its own `.cortex/` instead of writing into the user tier
(`findProjectUp` in `cmd/cortex/config.go`). The one exception is a CWD of
`$HOME` itself: its own `.cortex/` is `~/.cortex`, so that is the workspace
dir there.

Both files merge field-by-field (`mergeConfig` in `config.go`): a field
present in the project file overrides the same field from the user file;
everything else falls through. Neither file is required — with no config at
all, `cortex` targets `http://localhost:4000` (the conventional local
LiteLLM/OpenAI-compatible port) with no model pinned, which will fail to
connect unless something is actually listening there.

## The `backend` block

```json
{
  "backend": {
    "type": "openrouter",
    "endpoint": "https://openrouter.ai/api/v1",
    "key_env": "OPENROUTER_API_KEY"
  }
}
```

`backend.type` has exactly **one** value the code special-cases:
**`"openrouter"`** (case-insensitive, `Config.isOpenRouter()`). Setting it
turns on:

- the curated free-model default (see below) when no `models.code` is pinned;
- OpenRouter usage accounting on responses (`Usage.Include`);
- the OpenRouter reasoning-effort wire dialect instead of
  `chat_template_kwargs`;
- the startup preflight substitution check (below).

Any other value — including empty/unset, `"ollama"`, `"litellm"`, or
anything else — is treated identically: a generic OpenAI-compatible
chat-completions endpoint. `cortex` optionally probes that endpoint's
`/model/info` (LiteLLM's shape) at startup for auto window/thinking-mode
detection; an endpoint that doesn't serve it (a bare Ollama or
`llama.cpp --server`) just prints one note that discovery is unavailable
and expects `models.<role>.window` to be set by hand. There is no
Anthropic-native or Ollama-native request path in `cmd/cortex` — every
backend receives the same OpenAI-style chat-completions request body.

### Starting on a model that's loaded

On a fleet router that describes itself (switchboard's `x-fleet` headers), a session checks at startup that its models are up:

- **The code model isn't loaded:** the session uses the router's default model, or another loaded coding model, and says so. The config file isn't changed, and `/model <name>` switches back.
- **It's still loading:** the session keeps it and tells you.
- **A pinned helper model isn't up:** that job uses the code model.
- **Nothing suitable is up, or the router doesn't answer:** nothing changes.

If the model is swapped out in the middle of a session, the refused request recovers the same way: it waits when the model is loading, otherwise continues on another loaded coding model (or, for a pinned helper, the code model), and says so. Cortex never asks the router to swap a model back by itself; `/model <name>` does.

Each code-model switch is journaled (`model.substitution`). `network.self_heal: false` turns this off; the benchmark runners set it, so a run fails on a missing model instead of measuring a different one.

### `backend.fleet_control` — load the model `/model` switches to

On a fleet whose GPUs hold one model at a time (a "swap slot"), switching
models means loading one. A plain proxy such as LiteLLM answers a request for
a model that isn't loaded with whatever model *is* loaded, so `/model north`
appears to work while another model replies. A fleet-aware router such as
switchboard refuses the
request with a 409 instead. Either way, `/model` needs to load the model.

`backend.fleet_control` names the fleet's swap control plane. With it set,
`/model <name>` (and the `/model` picker) asks it to load the model and shows
the swap on one line that repaints in place: `north · unloading
glm-4.7-flash… 3s`, `north · loading… 12s`, then `north ready on RTX 3090 ·
18s`. It returns once the model can serve.
- Ctrl-C stops the wait, not the load.
- If the control plane refuses the load (another agent holds a lease on the
  slot, say) or the load fails, the session goes back to the previous model
  and prints why.
- If the control plane stops answering mid-swap, `/model` says so after a few
  missed polls instead of waiting out the five-minute timeout.
- On a non-interactive terminal each phase prints once, as a plain line.

```json
{ "backend": { "endpoint": "http://chatterbox:4000",
               "key_service": "chatterbox-litellm",
               "fleet_control": "http://chatterbox:4000" } }
```

The control plane answers `GET /v1/fleet/status?model=<id>` and
`POST /v1/fleet/load {"model": "<id>"}` (`cmd/cortex/fleetswap.go` documents
the shape). Both calls send the backend key (`key_env` / `key_service`) as a
Bearer token. The older unauthenticated `fleetctl` on `:4001` speaks the same
two calls. Unset, unreachable, or a model it doesn't manage (404): `/model`
only renames the request model, as before.

### `backend.provider` — OpenRouter provider routing

OpenRouter serves most open-weight models from several upstream providers
that differ in quantization, context length and sampling; by default it
load-balances across them and silently falls back on error. To make one
session one reproducible system (benchmarks, regression comparisons), pin the
upstream and forbid fallback:

```json
{
  "backend": {
    "type": "openrouter",
    "key_service": "cortex-openrouter",
    "provider": { "order": ["novita/fp8"], "allow_fallbacks": false }
  }
}
```

The object is sent verbatim as OpenRouter's request-body
[`provider`](https://openrouter.ai/docs/features/provider-routing) field on
**every** model request cortex makes — the coder, the `study`/`agent`/`learn`
subagents, the summarizer and the shell-risk classifier. Supported keys:
`order`, `only`, `ignore` (provider slugs like `"novita"` or endpoint tags like
`"novita/fp8"`), `allow_fallbacks`, `require_parameters`, `quantizations`,
`data_collection`. It is honored only when `backend.type` is `"openrouter"`
(never sent to any other backend), and a project-layer `provider` replaces a
user-layer one wholesale rather than merging key by key. With
`allow_fallbacks: false` a provider outage surfaces as an error — pair it with
`network.self_heal: false` if the model must not be substituted either.

## Auth

- `key_env` — the **name** of an environment variable holding the API key.
  Read at call time (`os.Getenv`); never written to disk. Every variable
  named by a `key_env` (backend or per-role) is also stripped from the
  environment of the agent's `bash` tool, so a model running `env` cannot
  copy cortex's credential into a transcript (`internal/tools/shellenv.go`).
- `key_service` — a macOS Keychain service name, read via
  `security find-generic-password -s <service> -w`. Used only if `key_env`
  is unset or its variable is empty.
- Model discovery (`/model/info`, behind `cortex model`, `cortex turn`, and
  the web UI model list) sends the backend-level key the same way, as a
  `Bearer` token, so it works against a LiteLLM proxy with a master key.
- Per-role `models.<role>.key_env` / `key_service` override
  `backend.key_env` / `backend.key_service` for that role only.

There is **no automatic fallback** to a provider-named environment variable
(e.g. `OPENROUTER_API_KEY`, `ANTHROPIC_API_KEY`) on this path — those names
only work because the examples in this doc set `key_env` to them explicitly.
(`OPEN_ROUTER_API_KEY`/`ANTHROPIC_API_KEY` auto-resolution exists in
`pkg/secret`/`pkg/llm.NewLLMClient`, but `cmd/cortex` does not call that
resolver.)

A backend requiring a key with none resolved is not rejected locally —
`cortex` sends the request and reports the provider's own auth error (e.g.
OpenRouter's `401 No cookie auth credentials found`).

## The code model

`models.code` is the one model you configure. Subagents and helper calls use
it too, unless you pin one to another model (see "Which model a job runs on").
A second role, `embed`, is parsed but **reserved**
— nothing on a live path resolves it yet (kept for a future semantic
`memory_search`). Five other role names that used to appear in older
configs or docs (`hard-code`, `reason`, `fast`, `rerank`, `tools`) are
inert, and so is any other unrecognized key under `models`: loading a
config with one just prints a one-line stderr warning and ignores the key.

Minimal pinned example:

```json
{
  "backend": {
    "type": "openrouter",
    "endpoint": "https://openrouter.ai/api/v1",
    "key_env": "OPENROUTER_API_KEY"
  },
  "models": {
    "code": { "model": "qwen/qwen3-coder", "window": 131072 }
  }
}
```

### Zero-config story

With `backend.type` set to `"openrouter"` and **no** `models` block at all,
the code model defaults to the top entry of the curated free-model table
(`cmd/cortex/curated.go` — currently `qwen/qwen3-coder:free`, a
large-context coder model):

```json
{
  "backend": {
    "type": "openrouter",
    "endpoint": "https://openrouter.ai/api/v1",
    "key_env": "OPENROUTER_API_KEY"
  }
}
```

At every session start, `cortex` does one bounded (4s) live check against
OpenRouter's `/api/v1/models`. If the curated pick has been retired or rate
limited, it substitutes the next surviving entry from the curated table, or
failing that discovers a `:free` model by a context/name heuristic —
prints one line naming old → new and why, and journals the event. This is
per-process only; the config file is never rewritten. A failed/slow check
(network down) just leaves the configured model unchanged — it never blocks
startup.

### Interactive first-run setup

A **true first run** is a run with **no** user config, **no** project
`.cortex/config.json`, and **no** `$CORTEX_BACKEND`. On a true first run,
`cortex` resolves a backend before the first turn and saves it to
`~/.cortex/config.json` (`PersistBackend`). It walks the `BackendResolver`
chain (`cmd/cortex/bootstrap.go`) in this order, and the first stage that
seats a backend wins:

1. **An OpenRouter key** in `$OPENROUTER_API_KEY` or the macOS Keychain
   entry `cortex-openrouter`. Saved as `backend.type: "openrouter"`,
   `backend.endpoint: "https://openrouter.ai/api/v1"`, and
   `backend.key_env` / `backend.key_service` naming where the key lives
   (the key itself is never written), and `models.code`
   seeded from the curated table's top pick.
2. **A model server on this machine or one it already knows**
   (`cmd/cortex/bootstrap_local.go`, `bootstrap_discover.go`). See
   "Finding a model server" below. The first candidate in precedence order
   with a usable model that answers a one-token test request wins. A server
   on another machine is used only after an explicit yes.
3. **The guided OpenRouter prompt** (terminal only): a pointer to
   https://openrouter.ai/keys and an `OpenRouter API key: ` prompt. Enter
   skips setup (nothing is written; `cortex` targets `localhost:4000` and
   reports a connection error). A pasted key is stored in the Keychain
   (service `cortex-openrouter`), exported into the current process, and
   saved like stage 1.

**Why a key comes first.** A key in the environment or the Keychain is
something the user set up on purpose; a running local server may be there
for other tools. With the picker (below), the key does not win before the
servers are shown: OpenRouter is the picker's first, recommended row, so
Enter (or ESC) keeps it and any server found is one arrow key away.
Without the picker (headless, no TTY, `NO_COLOR`), the key wins and the
confirmation names the server found too:

```
cortex: configured a openrouter backend (openrouter-env) — saved to ~/.cortex/config.json
cortex: also found Ollama with qwen2.5-coder:14b (32k context). To use it instead, see "Interactive first-run setup" in docs/configuration.md.
```

To use the local server instead, replace the saved file with the shape
shown under "Local model servers" below.

#### Finding a model server

First run looks on this machine only: `localhost`, and `host.docker.internal`
inside a container.

**Your other machines** are contacted only if you ask, and their names aren't
read before that. In the picker, choose **look on my other hosts** (the last
row). In a plain terminal, when nothing usable runs here, answer yes to
`Look for model servers on your other hosts?` (Enter means no). Headless runs
never look elsewhere. If you have an OpenRouter key and no local server, setup
uses the key without opening the picker.

When you ask, these hosts are tried, in order:

1. Non-loopback names in `/etc/hosts`.
2. `Host` entries in `~/.ssh/config`, addressed by their `HostName` when set.
   Wildcard patterns, `Match` blocks and code hosts (GitHub, GitLab, …) are
   skipped; `Include` is not followed.
3. Online Tailscale peers from `tailscale status --json`, by tailnet address.

Other hosts are resolved first: one that resolves to nothing is dropped,
and names that share an address (`chatterbox` in `/etc/hosts` and its IP in
`~/.ssh/config`) are probed once. At most 24 are kept.

**Ports**, on each host tried: 11434 (Ollama), 1234 (LM Studio), 8080 (llama.cpp,
LocalAI, MLX), 4000 (LiteLLM), 8000 (vLLM), 30000 (SGLang), 5000 (TabbyAPI),
5001 (KoboldCpp), 1337 (Jan), 52415 (exo). All candidates are listed
concurrently under one 2s deadline.

**What answered.** A server is identified by its replies, not its port:
Ollama's `/api/tags`, LM Studio's `/api/v0/models`, llama.cpp's `/props`,
then a plain OpenAI `/v1/models` (vLLM is told apart by `owned_by`, and its
`max_model_len` caps the window). A `401`/`403` with an OpenAI-style JSON
error means the server needs an API key: it gets a hint naming its endpoint,
never a seat. A bare `403` (macOS AirPlay Receiver holds `:5000`) is ignored.

**Trying it.** Before a model is used, `cortex` sends it one chat request for
one token. It can take a while, since it may load the model. In the picker the
request for the recommended model runs beside the list (`testing… 3s`, then
`ok` or `failed`), so the list opens right away; picking that model early waits
for the same request, and leaving the picker cancels it. Without the picker, a
server whose test request fails gets a hint and the next candidate is tried.

**The picker.** On an interactive terminal (and unless `NO_COLOR` or
`CORTEX_LOOP_RENDER=0` is set) every server found opens in one full-screen
picker (`cmd/cortex/bootstrap_picker.go`, the same inspector as `/model` and
`/sessions`), one row per model, grouped by host. This is the list after
looking on other hosts:

```
model servers · 30 checked in 0.3s · enter uses a model or adds a key · esc skips · remote servers get your prompts and code
❯ this machine             Ollama :11434  qwen2.5-coder:14b       14.8B  recommended · ok 0.4s
                                          llama3.2:3b              3.2B
  chatterbox (ssh config)  server :4000   —                              needs a key
  gibson (tailscale)       vLLM :8000     Qwen3-Coder-30B    64k    30B  remote
```

The recommended option comes first, so Enter alone takes it: with an
OpenRouter key already set up that is an `openrouter.ai  OpenRouter` row
(the curated free pick, `recommended · hosted`), and the
best server found is marked `best found`; ESC keeps OpenRouter. Typing
filters. Enter on another model sends it the test request first and uses it
if it answers; a failure is printed and the picker reopens with the row
marked. Enter on a server that needs a key asks for the key (not echoed),
then lists that server's models with it; the key is saved to the macOS
Keychain as `cortex-backend-<host>-<port>` and the config names it in
`backend.key_service` (where the Keychain is unavailable it lasts the
session, and `cortex` says to export `CORTEX_BACKEND_KEY`). Picking a remote
model is the yes for that machine. ESC skips to the next stage. Without the
picker, the one-question flow below applies.

**Another machine.** Your prompts and code would go to it, so:

- Interactive: `Found … at http://100.123.88.86:8000, from tailscale. That is
  another machine: your prompts and code will be sent to it. Use it? [y/N]`.
  Enter means no.
- Headless (`cortex turn`, piped input): never contacted. Set
  `CORTEX_BACKEND=…` to use one.

A remote server's models are not held to this machine's RAM tier (its own
hardware decides what it can run). A pick is saved with `Source`
`<kind>-network` instead of `<kind>-local`.

#### Local model servers

**Picking a model.** Embedding models, Ollama cloud entries, and models the
server says cannot call tools (Ollama `capabilities` without `tools`) are
skipped. The rest are ranked: models LM Studio has loaded first; then
models whose parameter count fits this machine's RAM tier (the code-model
size `cortex model` suggests — 3b / 7b / 14b / 32b — with 15% slack,
because servers report exact counts such as 14.8B for a "14b"), by
parameter count, with coding models (`coder`, `devstral`, `codestral` in
the name) counted double and known tool-calling families (`qwen`,
`gpt-oss`, `llama3`, `mistral`, `granite`, `glm`) counted 1.5x; then
oversized models, smallest first. `models.code` is set to the pick; every
other job runs on it too.

**Window.** The RAM tier's code window (8k / 32k / 32k / 64k / 128k),
capped by the model's own context length and — on LM Studio and llama.cpp
— by the context the server loaded the model with (`loaded_context_length`,
`/props` `n_ctx`). When the server's context is the limit, or LM Studio has
not loaded the model yet, `cortex` prints a note naming the fix
(`lms load <id> --context-length N`, `llama-server -c N --jinja`). Below
16k it also warns that the window is small for Cortex's prompt and tools.

**The Ollama context trap.** `cortex` talks to every backend through the
OpenAI-compatible `/chat/completions` path. Ollama's `/v1` endpoint maps
`temperature`, `top_p`, `stop`, `seed` and `max_tokens` into its runner
options but has no way to set `num_ctx` per request, so a model without a
`num_ctx` parameter runs at the server default (`OLLAMA_CONTEXT_LENGTH`;
4096 on Ollama 0.9), and a longer prompt is cut off by the server without
an error. Library models such as `qwen2.5-coder` and `llama3.2` set no
`num_ctx`. So when the picked model's `num_ctx` is below the window,
`cortex` creates a variant with `POST /api/create`
(`{"model": "cortex-<name>:<tag>-<N>k", "from": "<pick>", "parameters":
{"num_ctx": N}}`) — metadata only, no weights copied or downloaded — and
saves that name. Remove it any time with `ollama rm`. If the create fails
(an Ollama too old for that API), the base model is saved and a warning
names the fix (`OLLAMA_CONTEXT_LENGTH=N`).

At every session start with `backend.type: "ollama"`, `cortex` also asks
`/api/show` for the code model's `num_ctx` and prints a warning when it is
below `models.code.window` or unset. `cortex` cannot see the server's
`OLLAMA_CONTEXT_LENGTH`, so the unset case warns even when that variable
covers the window; giving the model its own `num_ctx` silences it. The
"model discovery unavailable" note is skipped when `models.code` pins both
a model and a window, since discovery has nothing left to supply.

**No usable model.** A server that answers but has nothing usable gets one
line with the fix, sized to the RAM tier — nothing is downloaded — and the
chain goes on to stage 3:

```
cortex: Ollama is running, but it has no model Cortex can use (Cortex needs a chat model that can call tools). To add one, run: ollama pull qwen2.5-coder:14b
```

**What a user sees.** On a terminal, one question; Enter or `y` accepts,
anything else falls through to the guided OpenRouter prompt:

```
Found Ollama with qwen2.5-coder:14b (32k context). Use it? [Y/n]
cortex: created Ollama model cortex-qwen2.5-coder:14b-32k (qwen2.5-coder:14b with num_ctx 32768); Ollama's OpenAI API cannot set the context per request, so the model carries it.
cortex: using Ollama with cortex-qwen2.5-coder:14b-32k (32k context) — saved to ~/.cortex/config.json
```

The saved file:

```json
{
  "backend": { "type": "ollama", "endpoint": "http://localhost:11434/v1" },
  "models": {
    "code": { "model": "cortex-qwen2.5-coder:14b-32k", "window": 32768 }
  }
}
```

When the picked model has fewer than 7B parameters, the prompt adds one
line before the question, because small models often fail at multi-step
agent work:

```
Found Ollama with llama3.2:3b (32k context).
Small models often fail at multi-step agent work. Press n to use a free hosted model instead.
Use it? [Y/n]
```

A non-interactive first run prints the same advice as a `cortex: note:`
line on stderr. A model whose size the server does not report gets no hint.

LM Studio and llama.cpp are saved the same way, with `backend.type`
`"lmstudio"` / `"llamacpp"` (treated as generic OpenAI-compatible backends)
and their `/v1` endpoint.

#### Non-interactive first runs

`cortex turn`, and the REPL with piped stdin, run stages 1 and 2 without
prompting — no secret is written, and the pick is a model the server
already has — and print every message on stderr (a turn's stdout stays the
answer only). They do nothing when anything answers on the default
endpoint (`localhost:4000`, the zero-config LiteLLM port), since that setup
already works without a config file. When no stage resolves a backend they
print one hint naming the config path and this doc, then proceed as before
(target `localhost:4000`). Other headless subcommands (`study`, `scan`,
`serve`, `discord`, …) never run this flow.

The chain's `SmokeProbe` stage is not wired: a stale curated pick
self-heals at every session start via the zero-config preflight check
described above, and a local pick is a model the server itself listed.

## `tools.*` gates

All fields live under a top-level `"tools"` object. `nil`/absent means the
tool ships enabled **except** `enable_effort_escalation` and
`steer_shell_reads`, which default off (opt-in behavior changes, not
availability kill-switches).

| Field | Gates | Default |
|---|---|---|
| `allow_delete` | `remove_path` (workspace-confined delete). `false` strips the tool from the wire entirely. | `true` |
| `delete_root` | The confinement root `remove_path` is restricted to (absolute path). | workspace root (`.`) |
| `enable_web` | Both `web_search` and `fetch_url`. | `true` |
| `enable_agent` | The `agent` general-implementation subagent tool. | `true` |
| `enable_scan` | The `scan_landscape` coder tool. | `true` |
| `enable_context_evict` | `context_evict`. | `true` |
| `enable_context_merge` | `context_merge`. | `true` |
| `enable_context_adjust_watermarks` | `context_adjust_watermarks`. | `true` |
| `enable_effort_escalation` | The stuck-guard's one-shot reasoning-effort escalation (`docs/thinking-models.md` §5c) — an engine behavior, not a tool. | `false` |
| `edit_format` | Which ONE file-edit tool the coder (and the `agent` subagent) gets: `"replace"` = `edit_file` (find/replace), `"patch"` = `apply_patch` (the `*** Begin Patch` envelope), `"auto"` or absent = `patch` when the code model's id contains `gpt-oss`, `gpt-4.1`, `gpt-5` or `codex` (families post-trained on that format), else `replace`. Resolved once per session from the code model; a later `/model` keeps it. Any other value is a config error. | `auto` |
| `steer_shell_reads` | The `bash` result notes for shell file access. Default (`false`/absent): shell reads (`cat`, `head`, `tail`, `tac`, `sed -n`, `grep`) carry no note, and a file created by a `>`/`>>` redirect or `tee` carries no note when it is scratch — outside the workspace (e.g. `/tmp`) or not tracked by git (one `git ls-files` in the workdir; outside a git repo, or if git fails, in-workspace files count as tracked). Shell rewrites of tracked files — and every in-place form (`sed -i`, `ed`, `perl -pi`, `awk -i inplace`, `python -c` …) — still get the note steering to `edit_file`/`write_file`. `true` restores the previous steering: a read note pointing at `read_file`/`outline`/`grep` on every shell read, and the `edit_file`/`write_file` note on every shell-created file. Runtime notes only; the `bash` tool description is the same either way. | `false` |

Every `false` above (other than the two opt-in behavior switches) strips
the corresponding tool declaration from the wire request, not just the
dispatch path — a disabled tool is invisible to the model, not just
refused if called (`session_core.go`'s `filterEnabledTools`).

Example disabling deletion and web access:

```json
{
  "tools": {
    "allow_delete": false,
    "enable_web": false
  }
}
```

## `tools.*` numeric caps

The gates above turn tools on/off; these size them. All optional, all
default to today's hardcoded value.

| Field | Default | Meaning |
|---|---|---|
| `curation_budget_tokens` | 16000 | `read_file` → `study` redirect threshold: a whole-file read estimated above this is refused and redirected to `study`. |
| `max_tool_output` | 10000 | Cap on tool output chars fed back into context (bash, oversized reads). |
| `outline_default_budget` | 4000 | `outline` tool's structure budget when the model omits one. |
| `read.default_range_lines` | 200 | `read_file`'s window when `start` is given without `end`. |
| `read.max_range_lines` | 800 | Cap on a single ranged `read_file`. |
| `read.max_read_bytes` | 24000 | Per-read byte ceiling (bounds very-long-line spans the line cap alone can't). |
| `read.image_max_bytes` | 1500000 | Cap on an image `read_file` may attach as an image content part (issue #217); a larger file is refused with the byte size and cap named. Images count toward the window at a documented per-image estimate (decoded bytes ÷ 3). |
| `grep.max_hits` | 100 | Cap on `grep` match count. |
| `grep.line_cap` | 1200 | Window width for a long matching line (centered on the match). |
| `grep.max_output_bytes` | 6000 | Total-output ceiling for one `grep` call. |
| `fetch_url.timeout_sec` | 20 | HTTP timeout for `fetch_url`. |
| `fetch_url.max_redirects` | 5 | Redirect cap for `fetch_url`. |
| `fetch_url.max_body_bytes` | 1048576 (1 MiB) | Download/parse ceiling for `fetch_url` and `web_search`. |
| `web_search.default_max_results` | 5 | `web_search`'s result count when the model omits `max_results`. |
| `web_search.maximum_max_results` | 10 | Cap on `web_search`'s `max_results` argument. |

## Model fields (`models.<role>`)

| Field | Meaning |
|---|---|
| `endpoint` | Overrides `backend.endpoint` for this role only. |
| `model` | Model id sent to the backend. |
| `window` | Context window size (tokens) used for budget/gauge math; auto-filled from `/model/info` when the backend serves it. |
| `max_tokens` | Per-request output-token cap. Defaults: 16384 (code), 8192 (study). |
| `temperature` | Overrides `backend`/global temperature for this role. |
| `key_env` / `key_service` | Per-role auth override (see Auth above). |
| `thinking` | Reasoning-effort intent — `false`/`true` (legacy bool), a level string (`"off"`/`"on"`/`"omit"`/`"low"`/`"medium"`/`"high"`), or `{"budget": N}`. See `docs/thinking-models.md`. It defaults to `"on"`. `"omit"` is the explicit send-nothing state: it sends no reasoning field at all, and the catalog/fleet cannot override it (unlike every other ask) — use it for providers or models that reject the reasoning parameter (an endpoint with parameter checks enabled 404s on it). It differs from leaving `thinking` unset, which still applies the role's default (`"on"`). |
| `vision` | Whether this role's model accepts **image input** (issue #216). A request carrying image content parts is only sent when the resolved verdict is true; a text-only model gets a clear error naming it, never a silent drop. Precedence: explicit `true`/`false` always wins; else, on an OpenRouter backend, the live model catalog's declared input modalities for the bound id (the startup `ListModels` the preflight already makes — an entry listing `image` input is accepted, one that doesn't is refused); else, still OpenRouter-only, the model id's capability tags (a `vision`-tagged id, e.g. one containing `vision`, `-vl-`, or `llava`); on any other backend, what the server itself reports: `supports_vision` in a router's `/model/info`, `vision` in Ollama's `/api/show` capabilities, type `vlm` in LM Studio's `/api/v0/models`, or `modalities.vision` in llama.cpp's `/props` (false when the server runs without the model's `mmproj` file). A server that reports nothing means false. The same ordering decides a `/model` switch (from the listing the session holds), so the switch and the role binding can't disagree. |
| `request_timeout_sec` | Per-request HTTP timeout for this role's model calls. Precedence: this field → `CORTEX_COMPAT_TIMEOUT_SEC` (env) → the historical default (10 min). |
| `max_send_attempts` | Retry ceiling for a transient failure (transport error, 429/5xx) on this role's calls. Default 3. |
| `retry_backoff_ms` | Base linear-backoff delay between retries (`attempt × retry_backoff_ms`). Default 500ms. |

These three are set on `models.code`. Every job that runs on the coder's model inherits them.

## `subagents.*` — subagent profiles

```json
{
  "subagents": {
    "seed_budget_tokens": 6000,
    "study": { "max_tokens": 8192, "max_iter": 12, "read_budget_bytes": 96000 },
    "agent": { "max_tokens": 8192, "max_iter": 20, "read_budget_bytes": 128000 },
    "learn": { "max_tokens": 8192, "max_iter": 12, "read_budget_bytes": 96000 },
    "learn_user": { "max_tokens": 4096, "max_iter": 8, "read_budget_bytes": 32000 }
  }
}
```

| Field | Default | Meaning |
|---|---|---|
| `seed_budget_tokens` | 6000 | Outline budget used to seed EITHER profile before its loop starts (shared — one constant, not per-profile, hence this lives at the top level rather than duplicated under `.study`/`.agent`/`.learn`/`.learn_user`). |
| `study.max_tokens` / `study.max_iter` / `study.read_budget_bytes` | 8192 / 12 / 96000 | The `study` subagent's output-token cap, tool-call iteration cap, and cumulative read-byte budget. |
| `agent.max_tokens` / `agent.max_iter` / `agent.read_budget_bytes` | 8192 / 20 / 128000 | The `agent` subagent's same three bounds. |
| `learn.max_tokens` / `learn.max_iter` / `learn.read_budget_bytes` | 8192 / 12 / 96000 | The background learning-loop subagent's (`docs/learning-loop.md`) same three bounds — a separate section from `.study` since the two profiles' bounds are independently tunable. |
| `learn_user.max_tokens` / `learn_user.max_iter` / `learn_user.read_budget_bytes` | 4096 / 8 / 32000 | The cross-project promotion subagent's (`docs/cross-source-learning.md` piece 1's promotion half, `cmd/cortex/learn_user.go`) same three bounds — a separate section from `.learn`: `learn_user`'s per-call seed is one candidate group's notes (small), not a whole capture-window digest, so lower defaults than `.learn`. |

### Changing a built-in profile

`study` and `agent` also take `model`, `system` (replaces the system prompt) and `tools` (replaces the toolset). `learn` and `learn_user` take `model` only: the harness depends on their prompts and tools, so other settings there are ignored with a warning.

### `subagents.profiles.<name>` — declare your own subagent

Each entry becomes a tool the coder can call by that name. It takes a `goal`, and optionally a `path` whose outline the subagent starts from.

```json
{
  "subagents": {
    "profiles": {
      "web_research": {
        "description": "Look up facts that aren't in the repository: releases, API docs, error messages. Returns a short sourced answer.",
        "system": "You research questions on the web. Search, read the most promising pages, and answer with the URLs you used. Say so when the sources don't settle it.",
        "tools": ["web_search", "fetch_url"]
      }
    }
  }
}
```

| Field | Default | Meaning |
|---|---|---|
| `description` | required | What the coder reads when deciding to call it. |
| `system` | required | The subagent's system prompt. |
| `tools` | required | Any of `outline`, `grep`, `read_file`, `write_file`, `edit_file`, `apply_patch`, `bash`, `web_search`, `fetch_url`, `memory_read`, `memory_search`. Subagents can't be given other subagents, `remove_path`, or memory writes. Either edit tool grants whichever one `tools.edit_format` leaves live. |
| `model` | the coder's live model | A model id on the same backend. |
| `max_tokens` / `max_iter` / `read_budget_bytes` | 8192 / 12 / 96000 | The same bounds as the built-ins. |

- Names are lowercase letters, digits and underscores, and can't match an existing tool. An invalid profile is skipped with a startup warning; the session still starts.
- Every existing gate still applies. `tools.enable_web: false` removes the web tools, `tools.enable_agent: false` turns off any profile that can change files or run commands, and risky shell commands are blocked inside every subagent.
- Web content read by a subagent taints the turn exactly as if the coder had read it, and the digest of a profile with web tools reaches the coder framed as untrusted data.
- A project config overrides a user config's profile of the same name field by field.

### Which model a job runs on

Subagents and helper calls run on the **code model**: the one the session is using right now, so they always land on a loaded model and follow `/model`. Pin one job to another model with `subagents.<name>.model`, where `<name>` is `study`, `agent`, `learn`, `learn_user`, a declared profile, or one of two helper calls that take only a model:

- `summarizer` condenses compacted history and oversized shell output.
- `shell_risk` classifies shell commands the safe path doesn't cover.

Both always run with reasoning off. The others can set `thinking` (the same forms as `models.code.thinking`); unset, they keep the coder's.

A pinned model that shares the code model's GPU slot (`swap_group`) evicts it on every call, so startup warns about it. Even on the same model, a server with one slot has to re-read the coder's prompt after a helper call; pin small, frequent jobs such as `shell_risk` to an always-on model if that's slow.

**`models.study` is deprecated.** One block used to set the model for `study`, `learn`, `learn_user`, `summarizer` and `shell_risk` together. It still does, with a warning, unless a job has its own `subagents.<name>.model`. To migrate, delete it, or move its model to the jobs that need it.

## `limits.*` — assorted byte/count ceilings

| Field | Default | Meaning |
|---|---|---|
| `max_tool_iterations` | 100 | Bounds the coder turn's tool-call loop. When the cap is above 10, the model gets one wrap-up note 10 tool-call rounds before the cap (counting the in-flight batch, so the count names exactly the rounds it still gets), and after a bound-forced finalize the turn gets one more tools-withheld round appending the leftover-debug / test-loss and turn-end-lint accounting to the answer (issue #161). |
| `max_instruction_bytes` | 16384 | Truncation cap on the seeded project-instructions file (the first present, in priority order, of `AGENTS.md`, `CLAUDE.md`, `.github/copilot-instructions.md` — see "Project instructions" below). An over-cap file is cut at this size and marked `...[<file> truncated]`. |
| `memory_index_cap_chars` | 4000 | Truncation cap on the injected PROJECT-tier memory-note index. |
| `user_memory_index_cap_chars` | 1500 | Truncation cap on the injected USER-tier memory-note index (`~/.cortex/memory`, shared across every project on the machine) — independent of `memory_index_cap_chars`; the user tier renders first, above it, in the turn-start injection. See `docs/cross-source-learning.md` piece 1. |
| `capture_excerpt_cap_chars` | 280 | Truncation cap on the final-answer excerpt the journal capture records. |
| `max_task_context_chars` | 800 | Truncation cap on the turn context folded into the shell-risk classifier's prompt. |
| `route_max_output_tokens` | 80 | Output-token cap on Discord's continue/new-change routing classifier. |
| `max_served_models_shown` | 40 | Cap on the served-model list `cortex model` prints (the full list is still in `--json`). |

### Memory tiers and the `scope` tool arg

`memory_write`/`memory_read`/`memory_search`/`memory_forget` all take an
optional `scope` argument: `"project"` (this codebase's `.cortex/memory` —
the default for write/forget) or `"user"` (`~/.cortex/memory`, shared across
every project on the machine). An unscoped `memory_read` shadows
project-over-user (a same-named project note wins silently); an unscoped
`memory_search` spans both tiers, tagging each hit `[project]`/`[user]`. No
config gate — every session with memory enabled gets both tiers. See
`docs/cross-source-learning.md` piece 1 and `docs/memory-tools.md`.

## `network.*` — bounded-probe timeouts and self-healing

| Field | Default | Meaning |
|---|---|---|
| `fleet_discovery_timeout_sec` | 4 | Timeout for the `/model/info` fleet-discovery probe. |
| `preflight_timeout_sec` | 4 | Timeout for the startup model preflight's `ListModels` call — also bounds the healing ladder's mid-session catalog fetch. |
| `self_heal` | `true` | Model self-healing (`docs/model-self-healing.md`). On: a model call failing with a healable class (model unknown/retired; rate-limited or 5xx after the transport's own retries) marks the model dead for the session, walks the curated `:free` ladder (then catalog discovery), and re-issues the same pending request on the replacement — one stderr notice + a `model.substitution` journal event per switch, `model.failure` when nothing recovers. The startup preflight also substitutes a **pinned** OpenRouter model missing from the live catalog. Off: the preflight reverts to curated-picks-only and a failing model simply surfaces its classified error. OpenRouter only — there is no free suite behind a local endpoint. The config file is never rewritten either way. |
| `ollama_probe_timeout_sec` | 2 | Timeout for the first-run setup's model-server listing (see "Finding a model server"). **Not actually reachable in practice**: this probe only ever runs on a true first run (no user config, no project config, no `$CORTEX_BACKEND` — see "Interactive first-run setup" above), which by definition means no config file exists yet to set this field from. Kept in the schema for documentation parity with the rest of `network.*`. |
| `compat_timeout_sec` | 300 | Sets the OpenAI-compatible client's fallback per-request timeout default (`pkg/llm`'s `DefaultCompatTimeoutSec`). Unlike every other timeout field on this page, **`CORTEX_COMPAT_TIMEOUT_SEC` (env) wins over this field** when both are set — matching the env knob's original subprocess-boundary rationale. A `models.<role>.request_timeout_sec` set explicitly still wins over both. |

## `serve.*` — `cortex serve` tunables

| Field | Default | Meaning |
|---|---|---|
| `port` | 7433 | Bind port when `--port` isn't passed on the command line (`--port` always wins over this). |
| `session_idle_timeout_min` | 30 | How long an untouched live session stays in memory before `SessionManager` evicts it (a later request transparently re-hydrates from disk). |
| `loop_cadence_floor_min` | 5 | Minimum non-zero interval a loop spec may run on (`internal/loops.CadenceFloorMinutes`). |
| `loop_auto_disable_strikes` | 3 | Consecutive failed firings that auto-disable a loop (D11's self-pacing tuning). |
| `project_sessions_limit` | 50 | Cap on how many sessions the `/api/projects/{name}/sessions` listing endpoint returns per project. |

## `prompt.*` — system-prompt customization

| Field | Default | Meaning |
|---|---|---|
| `file` | (unset) | Path to a file that replaces the built-in base system prompt. `~` expands; a relative path resolves upward from CWD (the AGENTS.md rule, so `.cortex/prompt.md` works from any subdirectory); truncated at the instruction cap. An unreadable or whitespace-only file warns on stderr and keeps the built-in — a broken path degrades to a working agent, never a silent empty prompt. A file-replaced base owns its own memory guidance: the built-in per-turn memory section (`memoryPromptSection`) is NOT injected on top of it — the memory INDEX note still injects either way (see `docs/memory-tools.md`). |
| `append` | (unset) | Text appended after the base prompt and the `attribution.*` line when one is on (and before any project-instructions section), whether the base is built-in or file-replaced. |

## Project instructions (seeded from the repo)

At session construction, Cortex seeds the system prompt with the repo's own
agent-instruction file. Resolution is **priority-ordered, first match wins —
no concatenation**: the first file present, in this order, is the one loaded
(`agentInstructionFiles`, `cmd/cortex/config.go`):

1. `AGENTS.md` — the cross-harness convention; stays first.
2. `CLAUDE.md`
3. `.github/copilot-instructions.md`

The list is deliberately short and documented in the code: every entry is a
file a real repo ships, and the order encodes intent (a repo with several
still loads exactly one).

Search rule: the walk starts at the working directory and goes up to the
filesystem root — the nearest directory from the CWD upward that contains any
candidate file wins, and within that directory the first file in the
priority order above is the one loaded (findUp semantics with the list
applied per level — a deeper directory's `CLAUDE.md` beats an ancestor's
`AGENTS.md`). The loaded file is trimmed, truncated at
`limits.max_instruction_bytes` (with a marker naming the file), and appended
to the system prompt as a
`# Project instructions (<file>)` section — the header names the file, and
`/context`'s system legend row shows it, so the seed always says where it came
from. When no candidate file exists anywhere up the chain, no section is
added (behavior identical to the old AGENTS.md-only rule).

The explicit-root leg (`--project`, serve) resolves the same list at the
project root via `Workspace.Instructions()`; the two legs are provably
identical for the same resolved file (`TestProjectInstructionsEquivalence`).

## `repl.*` — interactive REPL tunables

| Field | Default | Meaning |
|---|---|---|
| `ticker_interval_ms` | 1000 | Wall-clock refresh period of the "thinking… Ns" elapsed label during a streaming turn. |
| `gauge` | `"zones"` | Style of the two-zone context gauge shown in the prompt row: `"zones"` (default — two humanized numbers separated by a divider character, e.g. `10k` + divider + `100k`; zone A/head and the divider render gray, zone B/tail carries the green→yellow→red pressure color — near-limit is the only state that shouts), `"blocks"` (Unicode Block Elements eighth-block sparkline ramp bar, 9 levels), `"braille"` (braille density-ramp fill bar, 9 levels), `"ascii"` (structure-safe fallback ramp bar, 5 levels, no unicode), or `"numeric"` (the pre-bar "used/window" text). This setting is prompt-row-only — `/context` renders its own fixed 8×16 glyph grid over the whole model window (`cmd/cortex/context_grid.go`) regardless of `gauge`. |
| `project_summary` | `false` | Ask the model for a 1-2 sentence project summary at startup and show it as the banner's `Project:` line. It runs a full model turn before the first prompt (the model may read files) and that turn stays in the session's history. Needs `skills.enabled`, which gates the whole block. |

The braille spinner set was removed (2026-07-19); there is deliberately no
spinner-cadence knob. The line editor's own 90ms live-redraw tick
(`internal/lineedit`) is a separate, lower-level rendering loop from the
thinking-ticker above and was evaluated but left hardcoded — wiring it would
add a second, easily-confused REPL timing knob for a redraw-smoothness
concern nobody has asked to tune.

## `discord.*` — Discord adapter tunables

| Field | Default | Meaning |
|---|---|---|
| `typing_refresh_sec` | 8 | How often the typing indicator is re-triggered during a long turn. |
| `risk_approval_timeout_sec` | 120 | How long a risky-command approval prompt stays open before lapsing to headless-Blocked. |
| `progress_edit_interval_ms` | 1500 | Throttle on live status-message edits during a turn. |
| `route_confidence_threshold` | 0.8 | Confidence bar the continue/new-change router must clear to reset the session; must be in `(0, 1]` when set. |

`typing_refresh_sec`/`risk_approval_timeout_sec`/`progress_edit_interval_ms`
are process-wide (set once at `cortex discord` startup);
`route_max_output_tokens` (`limits.*`) and `route_confidence_threshold` are
read per-session from the live `*CortexSession`'s config.

## `context.*` — two-zone working-set fractions

```json
{
  "context": {
    "tail_high_fraction": 0.5,
    "tail_drain_fraction": 0.333,
    "outline_fraction": 0.125,
    "in_turn_demotion": true,
    "in_turn_keep_recent": 6,
    "keep_reasoning": true
  }
}
```

| Field | Default | Meaning |
|---|---|---|
| `tail_high_fraction` | 0.5 (W/2) | Fraction of the window at which the hydrated tail (zone B) triggers demotion — `docs/context-architecture.md`'s high watermark. |
| `tail_drain_fraction` | 1/3 ≈ 0.333 (W/3) | Fraction of the window demotion drains the tail down to — the low watermark. Also gates `recall`'s output size (`tool_deps.go`). |
| `outline_fraction` | 0.125 (W/8) | Fraction of the window the demoted-turn outline (zone A) may grow to before it folds via the summarizer. |
| `in_turn_demotion` | `true` | Gate for **in-turn demotion** (issue #171): before each main-loop send, if the current turn's accumulated tool results have outgrown the high watermark, the oldest are swapped for one-line recall-citable stubs in the wire copy only. **Absent/`null` means enabled** — an availability kill-switch, matching the `tools.enable_context_*`/`enable_web` precedent that an absent key must not disable a shipped capability. `false` turns the whole in-turn path off (byte-for-byte today's behavior). |
| `in_turn_keep_recent` | 6 | How many of the turn's most-recent tool results always stay verbatim under in-turn demotion — even over budget, the newest few are what the model is actively working from. An explicit value `<= 0` is rejected at load; absent/`null` means the default (6). |
| `keep_reasoning` | `true` | Keep the model's **reasoning within a turn**. A hybrid-thinking model's response `reasoning_content` (or its `reasoning` alias) is captured onto the assistant message and sent back as `reasoning_content` on that message in the next step's request — **only for the current turn's assistant messages** (those after the last user message, the same boundary Qwen3's chat template renders), so the model continues its plan instead of re-deriving it every tool call. Prior turns' reasoning is never sent. It is also persisted to the session transcript (`.cortex/sessions/*.jsonl`) as a separate `reasoning_content` field, secret-redacted like `content`, for trajectory analysis — never replayed on resume. Sent reasoning is booked in the in-turn demotion estimate, and when over budget the turn's **older reasoning is shed first** (all but the newest, oldest-first) before any tool result is stubbed. Scoped to the OpenAI-compatible path: never sent when `backend.type` is `openrouter`. **Absent/`null` means enabled** (same availability-kill-switch precedent as `in_turn_demotion`); `false` turns the whole feature off — the request is byte-for-byte the pre-feature one and nothing is persisted. Turn it off for a server that rejects `reasoning_content` on input messages. |

**These are eval-verified defaults** — `cmd/cortex/context_eval_test.go`'s
deterministic Δ suite and the live fleet eval
(`context_eval_live_test.go`, `CORTEX_LIVE_FLEET=1`) both run at the
defaults above (W/2, W/3, W/8); changing them moves the working set off the
configuration those evals actually exercised. The loader enforces a safety
inequality (below) so a bad combination fails fast at config load rather
than surfacing as a live prompt-size regression.

Each field is an independent fraction of the resolved window `W`
(`windowSize()`) — a pointer, like `route_confidence_threshold`, so an
explicit-but-invalid `0.0` is distinguishable from "not set." **Bit-identical
subtlety**: when a field is unset, the resolver uses the ORIGINAL
integer-division expression (`W/2`, `W/3`, `W/8`) verbatim, not
`W * defaultFraction` — integer division and float multiplication are not
guaranteed to agree for every `W`, and "omitted config reproduces today's
value exactly" is the whole point of the defaults above. Float math (
`int(float64(W) * fraction)`) only runs once a field is explicitly
configured (`cmd/cortex/config.go`'s `tailHighWatermark`/
`tailDrainWatermark`/`outlineBudget`).

**The safety inequality**, enforced at load time whenever ANY fraction in this
section is explicitly set (an absent `context` section skips validation
entirely):

- Each fraction must be in `(0, 1)`.
- `tail_high_fraction` must be strictly greater than `tail_drain_fraction`
  — demotion needs hysteresis (the tail must grow past the drain target
  before demoting fires, or every turn re-triggers it).
- `tail_high_fraction + outline_fraction + 0.16 <= 0.8` — the dormancy
  inequality. `0.8` is the hardcoded compact-trigger threshold
  (`compactThreshold`, `main.go`; Derek's option-2 decision keeps it out of
  this config group). `0.16` (`contextPrefixHeadroom`, `config.go`) is a
  conservative constant standing in for the two zone-A pieces this section
  doesn't configure — the system prompt (+ the seeded project-instructions
  file, capped by
  `limits.max_instruction_bytes`) and the memory index (capped by
  `limits.memory_index_cap_chars`) — sized against the smallest window these
  caps would plausibly still run against (`fallbackWindow`, 32768) so a
  smaller real window only makes the guarantee more conservative, never
  less. At the shipped defaults this leaves a deliberately thin (0.015)
  but real margin: `0.5 + 0.125 + 0.16 = 0.785 <= 0.8`.

Unset fields resolve to their documented default fraction for these two
cross-field checks — setting only `tail_high_fraction` still validates
against the *default* `tail_drain_fraction`/`outline_fraction`, not a
skipped check. A rejection names the inequality and the offending numbers,
e.g. `context: tail_high_fraction (0.7000) + outline_fraction (0.2000) +
prefix_headroom (0.1600, system prompt + memory index slack) = 1.0600
exceeds the compact trigger (0.8000) — …`.

The two in-turn demotion fields are **independent** of the fraction group:
`in_turn_demotion` is a plain availability flag (no range to validate), and
`in_turn_keep_recent` is validated on its own — an explicit value `<= 0` is
rejected at load with `context.in_turn_keep_recent must be a positive
integer (…)` — even when no fraction in the section is set (a config that
names only `in_turn_keep_recent` is still checked). Behavior is documented in
`docs/context-architecture.md`'s in-turn demotion section.

## `skills.*` — Agent Skills discovery

Cortex discovers [Agent Skills](https://agentskills.io/specification) (the
open, Linux-Foundation-governed standard): a directory `<name>/` containing a
`SKILL.md` whose YAML frontmatter declares `name` (must equal the directory
name) and `description`. Only `name`+`description` are ever injected into
context — the progressive-disclosure design the spec calls for; the body,
and any `scripts/`/`references/`/`assets/` it points at, load on demand via
`read_file`, exactly like any other file. See `internal/skills`.

```json
{
  "skills": {
    "enabled": true,
    "index_max": 20,
    "dirs": ["/absolute/path/to/skills"]
  }
}
```

| Field | Default | Meaning |
|---|---|---|
| `enabled` | `true` | Availability kill-switch for discovery + index injection (nil/absent means enabled, like `tools.enable_web`). |
| `index_max` | 20 | Caps how many discovered skills the turn-start index lists; over-cap discovery appends one line noting how many were omitted rather than truncating silently. |
| `dirs` | (unset) | Overrides the four default discovery roots below **entirely** (not merged) when non-empty. |

Absent `dirs`, discovery walks these four roots, in precedence order —
project wins over user, cortex-native wins over compat:

1. `./.cortex/skills`
2. `./.claude/skills` (Claude Code compat)
3. `./.agents/skills` (Codex/generic compat)
4. `~/.cortex/skills` (`$CORTEX_HOME/skills` when set)

A name collision across roots resolves to the FIRST root that defines it —
later roots' same-named skill is silently shadowed. An invalid `SKILL.md`
(bad name charset, name/directory mismatch, description out of the spec's
1-1024 char range, missing frontmatter, or a description folded across
multiple lines — unsupported in v1, see `internal/skills`' package comment)
is skipped with one warning line on stderr; it never blocks discovery of the
rest.

The rendered index is injected at turn start alongside the memory index
(`cmd/cortex/turn.go`), in the same fixed wire slot — coder-only: the
Study/Learn/Agent subagent profiles are seeded from their own static system
prompt and never see it. `/context` surfaces it as a `skills` row (░ glyph)
in the grid legend when non-empty.

### The built-in default skill

Beyond filesystem discovery, Cortex ships one built-in default skill —
`writing-config` — embedded in the binary (`cmd/cortex/default_skills.go`).
It appears in the turn-start index like any discovered skill, but its
`SKILL.md` is served from the embedded text (a `read_file` of the virtual
path `<default skills>/writing-config/SKILL.md` returns the body without
touching the filesystem). A filesystem skill named `writing-config` in any
discovery root **shadows** the built-in (the same name-collision rule:
first definition wins), so a project can replace it with its own playbook.
The `skills.enabled` kill-switch hides the default skill too — when
disabled, the index is empty and the `read_file` intercept is not reached.

## `attribution.*` — commit and PR attribution markers

Marks work Cortex authors: a trailer on commits, and a footer the agent is
asked to put on pull request bodies. On by default.

```json
{
  "attribution": {
    "enabled": true,
    "commit": "Co-Authored-By: Cortex (<model>)",
    "pr": "Generated with Cortex",
    "include_model": true
  }
}
```

| Field | Default | Meaning |
|---|---|---|
| `enabled` | `true` | `false` turns attribution off entirely: no trailer is added anywhere and the system prompt carries no attribution line. |
| `commit` | `Co-Authored-By: Cortex (<model>)` | The commit trailer line. `<model>` is replaced with the code model's name. An explicit `""` turns off commit attribution only (and survives the user→project merge). |
| `pr` | `Generated with Cortex` | The line the system prompt asks the agent to end pull request bodies with. No `<model>` substitution. An explicit `""` turns off PR attribution only. |
| `include_model` | `true` | `false` removes the model from the trailer: ` (<model>)` is stripped (and any other `<model>` token). The same happens when no code model is known. |

The default trailer has no email address. GitHub only credits a
`Co-Authored-By` trailer in its contributor UI when it has the form
`Name <email>`, so set `commit` to include one if you want that.

### Where it applies

- **System prompt (every coder session).** When attribution is on, one line
  is added to the coder's system prompt, after the base prompt and before
  `prompt.append` and the project-instructions section (AGENTS.md, or the
  fallback files — see "Project instructions" above). It names the trailer (with the code model
  resolved at session start) and the PR footer verbatim, e.g. *Attribution:
  end every git commit message you author with the trailer line
  "Co-Authored-By: Cortex (qwen3-coder)", and end every pull request body you
  write with the line "Generated with Cortex".* A surface set to `""` is left
  out of the line. This covers the REPL, `cortex turn`, `cortex serve`,
  `cortex discord` and loop firings, which all build their session the same
  way. It is fixed for the session's lifetime (it is part of the cached
  prefix), and a resumed session keeps the system prompt stored in its
  transcript.
- **PR footer: prompt only.** Cortex never creates a pull request itself, so
  the footer has no mechanical backstop; whether a PR body ends with it is up
  to the model following the line above.
- **`cortex change commit`, loop-firing commits, Discord WIP checkpoints.**
  These commit mechanically through `git interpret-trailers --if-exists
  addIfDifferent --trailer <trailer>`: a message that already carries the
  identical trailer is not given a second copy, and a different trailer (a
  human `Co-Authored-By`, say) is kept alongside it. The model comes from
  `models.code` in config (no fleet discovery); without one, the model part
  is dropped. `cortex change commit` and the Discord checkpoint load config
  from the current directory; a loop firing uses its session's config.
- **`git commit` run by the agent through the `bash` tool.** Before the
  shell-risk gate classifies the command, the tool splices
  `--trailer='<trailer>'` in directly after `commit` (so it lands before any
  `--` and pathspecs), single-quoted so `$`, backticks and quotes in the
  template are never expanded. The gate and any confirmation prompt see the
  rewritten command. The trailer names the session's current code model. It
  is only applied when the whole command is one simple `git commit …`
  invocation that doesn't already contain the trailer text. Pipelines,
  `&&`/`||`/`;` chains, redirections or heredocs, subshells and command
  substitution, `git` options before `commit` (`git -C dir commit`),
  `--amend`, and `-F -`/`--file=-` are left exactly as written. When a
  command left alone this way still contains `git commit` and couldn't be
  parsed as one simple command, or reads its message from stdin (and isn't
  an `--amend`), the tool result gets a note naming the trailer the message
  should end with.

### What is recorded

Every commit Cortex makes is journaled, so compliance is measured rather than
assumed. Two records cover it:

- **`loop.run`'s `attributed` field** — the loop firing's own view: did the
  commit this firing landed carry the trailer (omitted when false, or when the
  firing made no commit at all).
- **`attribution.commit`** (machine-level journal,
  `~/.cortex/journal/attribution/`) — one event per commit the harness sees,
  from whichever path made it: the `bash` tool's backstop, `cortex change
  commit`, or the Discord WIP checkpoint (which shares that function). It
  carries the session and turn where there is one, the project, the command,
  and an `outcome` naming what the backstop decided: `added`,
  `already_present`, `skipped_unparseable`, `skipped_amend`, `skipped_stdin`,
  or `disabled` (attribution off — recorded too, so the off periods are
  visible).

Each `attribution.commit` event is written twice over a commit's life, told
apart by `verified`. The intent write goes down before the command runs, so a
commit that never happened (a refused command) still records why it was left
alone. After a run that succeeded, a second event carries `sha` and
`trailer_present` — the resulting commit's hash and whether `git log -1`
actually finds the trailer in its message. That second line is the fact; the
first is only the intent, and the two can disagree in the direction that
matters: a pipeline the backstop refused to rewrite (`skipped_unparseable`)
may commit anyway, and the verified event then reports `trailer_present:
false`. Loop firings therefore write both records for the same commit and
never contradict each other. A commit that was refused outright — not on a
change branch, nothing to commit — writes no `attribution.commit` at all: the
reason already reaches the caller, and an entry naming a SHA the repository
doesn't have would be worse than no entry.

Reading the stream back is `journal.LatestAttributionCommits`, or plain `jq`
over the segments. See [`docs/journal.md`](journal.md) for the class.

## Project commands, post-edit hook and workspace trust

Cortex discovers each project's own `format`/`lint`/`test`/`build` commands
from its manifests, and runs them after edits — but only in a workspace you
have trusted. This section is the single reference for that whole feature:
how the commands are found, when each runs, the trust gate, the mode switch,
and the budgets. The config keys involved live under `project`:

```json
{
  "project": {
    "commands": {
      "format": "custom-fmt -w {file}",
      "test": "go test -race ./..."
    },
    "trusted": ["/home/u/real-repo"]
  }
}
```

`commands`: keys are the four command roles `format`, `lint`, `test`,
`build`; each value is the shell command line for that role. Unknown
keys and blank values are ignored.

`trusted`: the workspace trust list (documented with the post-edit hook
below) — USER config only, managed with `cortex project trust`.

A command carrying the `{file}` placeholder is per-file: the post-edit hook
(below) substitutes the file just written. A command carrying `{dir}` is
per-package: the hook substitutes the file's `"./"`-prefixed package
directory, relative to the project root (`"./"` for a root-level file) —
the correct unit for cross-file tools (`go vet` type-checks a whole
package, so `go vet {dir}` never reports spurious `undefined:` for a symbol
defined in a sibling file). Commands without either placeholder apply to the
whole project and are reported but never auto-run per edit.

The same keys can be declared under a `## Commands` section of the
RESOLVED instruction file — the same file, resolved the same way, as the
system prompt's [Project instructions](#project-instructions-seeded-from-the-repo)
section: priority-ordered, first match wins (`AGENTS.md`, then
`CLAUDE.md`, then `.github/copilot-instructions.md`), capped at
`limits.max_instruction_bytes`.

```markdown
## Commands

- format: custom-fmt -w {file}
- lint: golangci-lint run
```

Only list items shaped `- <role>: <command>` in the LAST `## Commands`
section are read (roles case-insensitive, limited to the four roles);
the rest of the file is untouched. Precedence is field-by-field:
**config.json beats the instruction file, which beats discovery** — the
manifests
(`go.mod` → `gofmt -w {file}` / `go vet {dir}` / `go test ./...` /
`go build ./...`; `package.json` scripts — reported as their runnable npm
form, `npm run <script>` (or the bare `npm test` for the test script),
because a script body like `tsc -p tsconfig.json` only runs inside npm,
which puts node_modules/.bin on PATH and runs pre/post hooks — or
prettier/eslint deps; `pyproject.toml`'s `[tool.ruff]`/`[tool.black]` +
pytest; `Cargo.toml`; make targets named format/lint/test/build). Resolution happens once per
session in `resolveProjectCommands` (`cmd/cortex/session_core.go`), which
reads the resolved instruction file at the workspace root directly — the
single parsing path for that section — and labels the source with the
file's name (e.g. `CLAUDE.md`). A user-level `project.commands` entry
beats an instruction-file declaration for the same role, like every other
field-by-field merge.

| Field | Default | Meaning |
|---|---|---|
| `command_timeout_sec` | 10 | Per-command budget (seconds) for each hook run: the per-edit format and each turn-end lint run (capped at the time left in `turn_lint_budget_sec`). A slow formatter or linter is cut off here and the note/receipt reports the elapsed time. |
| `turn_lint_budget_sec` | 60 | TOTAL wall-clock budget (seconds) for the turn-end lint pass. It caps the whole pass at once: a lint run that has not started when the budget is spent is not run, and a run in progress is cut off at the budget (the deadline travels into the run). A slow linter is reported as a budget hit in the receipt, not as a per-file timeout. |

**The post-edit hook.** After `write_file`/`edit_file` lands, the session
runs the project's format command on the file just touched, so an
unformatted file never reaches review. It is FORMAT-ONLY: lint is slow and
noisy per edit (clippy, eslint), so it is not run per edit. Instead, on a
TRUSTED workspace in `"all"` mode, lint runs ONCE at the turn end, over the
distinct files the turn touched (the `write_file`/`edit_file` paths,
including the `agent` subagent's, minus any the turn deleted since) —
one run per file for a `{file}` lint, one run per distinct package dir for
a `{dir}` lint. Findings reach the model in one more tools-withheld
(finalize) round, and appear in the REPL, in `cortex turn`'s stderr and its
`lint` JSON field, and in the turn's journal capture. A turn that ran
tools emits a measurement-only receipt on stderr and under the `receipt`
JSON key, listing files changed (`git diff --stat` plus untracked files),
the exit codes of the model's own runs of the project's test/build
commands (`not run:` when the run was refused or blocked), and the files
the format hook failed on; it is saved as a transcript note and never
shown to the model (issue #219), except as follows.

**When the answer contradicts the receipt** (issue #221). An answer that says
the tests or the build pass when the last recorded run exited non-zero, or
that the tests pass or were run when none ran, is sent back to the model
once, tools withheld, with the claim and the measured fact. If the new answer
drops the claim, it becomes the reply and the receipt notes the correction.
Otherwise (the claim is repeated, or the request fails) the original reply is
kept, the turn still succeeds, and the reply is labeled `answer contradicts
the receipt: …`: on `cortex turn`'s stderr and under its
`receipt_contradiction` JSON key, in the serve turn response under the same
key, under the receipt in the REPL, at the end of a Discord reply, and with
the receipt in the transcript note and the journal. In a plan run each step's
answer is checked against that step's runs. The check uses no model and has
no switch; a project with no known test or build command is never checked,
and doubtful cases (a claim about some of the tests, or a turn that also ran
a command the receipt cannot read, such as a pipeline) are left alone.

**The mode switch.** `tools.post_edit_hook` controls how much the hook
does: `"off"` (nothing runs), `"format"` (only the per-file format command
per edit — lint is skipped), or `"all"` (default: the per-file format
command per edit, plus the turn-end lint pass over the turn's touched
files). Precedence: the
`CORTEX_POST_EDIT_HOOK` env var (same values), then the project config's
`tools.post_edit_hook`, then the user config's, then the default `"all"`.
An operator can lower it (the REPL's `/hook` command, the per-call
`hook: "skip"` argument on `write_file`/`edit_file`) but nothing RAISES it
above the configured ceiling — an agent can skip one call, never enable a
mode. Trust is never affected by the mode.

**Workspace trust is the ONLY gate.** Trust is a persisted,
per-workspace, USER-level decision: the user config's `project.trusted`
list (below), set with `cortex project trust`. It is read ONLY from the
user-level config — the repository's own `.cortex/config.json` is never
on the read path, so a repo can never mark itself trusted (the merge
drops the project-level `project.trusted` copy; `mergeProject`).
Default: no entry, untrusted. On an UNTRUSTED workspace the hook runs
NOTHING: a trusted repo may use repo-local binaries
(`./node_modules/.bin/eslint`, `./bin/fmt`) of any language, so there is
no per-tool allowlist to run — the trust decision authorizes running
what the repo configures. The first edit of a session on an untrusted
workspace gets a one-line "post-edit hook inactive" note (later edits
stay silent) unless the hook mode is `off` (`tools.post_edit_hook`,
`CORTEX_POST_EDIT_HOOK`, `/hook off`, or a per-call `hook: "skip"`): with
the mode off the result carries no note, and the note stays due for the
session's first edit with the hook on. A trusted workspace gets no note.

On a TRUSTED workspace, the per-edit format command runs when it applies:
the command must be per-file (a whole-project format has no argument to
substitute per edit) and applicable to the file's extension (a manifest-set
like gofmt's `.go`; a declaration or script with no recognized toolchain
applies to all files). It runs as a plain argv — the template is split once
and `{file}`/`{dir}` are each substituted as a single argument AFTER the
split, exec'd directly with no shell, so a path is always one inert
argument. A template containing shell syntax (pipe, chain, redirect,
command substitution, subshell, or newline) cannot run without a shell and
is skipped with a note — its intent is unexpressible, not dangerous. The
format command gets the per-command budget (default 10s); a timeout or a
non-zero exit is folded into the tool result as a note (capped at 2000 bytes
of output), appended after the tool's own observations about the change
(`edit_file`'s line delta and removal warning, and the large-deletion note
either tool adds). The hook never fails the edit — the result of the write
stands regardless.

**`project.trusted` — the workspace trust list.** A list of workspace
root directories the operator has decided are trusted — the only gate
for the post-edit hook (above). Lives in the USER config only; managed
with:

```
cortex project trust add <root>     # trust a workspace root (idempotent)
cortex project trust remove <root>  # untrust it (errors if not listed)
cortex project trust list           # show the trusted roots
```

Editing round-trips the whole user config, so a trust edit never
clobbers other settings (unknown top-level keys are preserved). Absent
or empty means no workspace is trusted — the safe default.

**Inspecting the resolved set.** `cortex project commands` prints the
resolved format/lint/test/build commands, one per line (or a JSON document
with `--json`), each carrying `role`, `command`, `source` — the manifest
name when discovered, `config.json` when declared in `project.commands`, or
the instruction file's name (`AGENTS.md`, `CLAUDE.md`,
`.github/copilot-instructions.md`) when declared in its `## Commands`
section — and `when`: when the post-edit hook runs this command NOW, for
this workspace and session. `when` is one of: `per-edit` (a per-file
format command, trusted workspace, hook mode format or all), `turn-end`
(a lint with `{file}`/`{dir}`, trusted workspace, hook mode all), `never`
(the test and build roles, or a whole-project format/lint — the hook never
auto-runs those), `inactive: workspace untrusted` (nothing runs on an
untrusted workspace), or `inactive: hook mode <mode>` (a trusted workspace
whose hook mode would not run this role now). `when` is computed from the
user-config trust list and the effective hook mode (the `CORTEX_POST_EDIT_HOOK`
env var, then the config's `tools.post_edit_hook`, then the default `all`).
`--project <name>` targets a registered project (from the registry) instead
of the CWD-derived workspace root — the same pair the hook uses in a
session.

## `decide` — the parallel shadow decider

A second, small model that watches each turn and answers closed-choice
questions about it (next move, looping, whether the final reply's claims are
backed by the record) — see [`decide.md`](decide.md). **Shadow only:** every
answer is journaled (`.cortex/journal/decide/`, `decide.shadow`) with what the
agent actually did next, and none is ever shown to the coding model. The
coder never waits on it.

**Off by default, and honored only from the user config**
(`~/.cortex/config.json`). The decider sends excerpts of the turn — the task,
recent tool calls and their clipped results, the final reply — to its own
endpoint, which can differ from the coding model's: a new outbound path. A
project's `.cortex/config.json` is controlled by the repository, so its
`decide` block is never read (the `project.trusted` rule). The decider is also
refused when `CORTEX_LOCAL_ONLY` is set, and a session that starts one says so
once on stderr, naming the destination.

```json
{
  "decide": {
    "backend": "chat",
    "endpoint": "https://openrouter.ai/api",
    "key_service": "cortex-openrouter",
    "model": "nvidia/nemotron-3-super-120b-a12b:free",
    "questions": ["next_move", "looping", "claim_check"],
    "max_calls": 200,
    "timeout_sec": 30,
    "drain_sec": 20
  }
}
```

| Field | Default | Meaning |
|---|---|---|
| `backend` | `""` (off) | `"chat"`: any OpenAI-compatible endpoint, asked for strict JSON. `"null"`: off. `"logprob"`: reserved, refused (not implemented). |
| `endpoint` | — | Required for `chat`. Base URL; `/v1` is appended when missing. |
| `key_env` / `key_service` | — | Where the endpoint's key lives — an env var, else a keychain service (the `models.<role>` resolution, no provider fallback). |
| `model` | — | Required for `chat`. |
| `questions` | `next_move`, `looping`, `claim_check` | Which questions to ask. `recall_target` is opt-in and asked only when the session outline has citations to offer. |
| `max_calls` | `200` | Decider calls per session; past it, points are journaled as `budget`. |
| `timeout_sec` | `30` | One decision's deadline. A slow, rate-limited, or off-menu answer becomes a non-`ok` status — never an error the agent sees. |
| `drain_sec` | `20` | How long session close waits for decisions still in flight (the finalize claim check) after the answer is out. Delays process exit only. |

At most one decision is in flight; a tool round that ends while one is
running is journaled as `busy`. Because the engine sends the next request
the moment a tool round ends, a decision can at best be ready for the send
after the agent's next round — `rounds_late` in each row records how far
behind it actually was.

## Validation

Every field above is optional; 0 (or, for `route_confidence_threshold` and
every `context.*` fraction, absent/`null`) means "not set — use the
default." An EXPLICIT nonsensical value — negative for any of the
count/byte/timeout fields, `route_confidence_threshold` outside `(0, 1]`, or
a `context.*` combination violating the range/hysteresis/dormancy invariants
above — is a fatal config-load error: `cortex` prints `cortex: <path>:
invalid config: <field> must be positive, got <value>` (or the
threshold-/context-specific message) to stderr and exits 1 rather than
silently falling back to the default. Unknown keys anywhere under a
recognized section (or an entirely unrecognized top-level section) are
ignored, not errors — the same forward-compatible behavior
`models.<role>`'s unknown-role warning already had.

## Environment variables

| Variable | Effect |
|---|---|
| `CORTEX_BACKEND` | Fallback `backend.endpoint` when config sets none. |
| `CORTEX_HOME` | Redirects the whole user-level state tree (`config.json`, journal, session registry) off `~/.cortex`. |
| `CORTEX_LOOP_STREAM` | `0`/`false`/`no`/`off` disables token streaming. |
| `CORTEX_LOOP_RENDER` | `0`/`false`/`no`/`off` disables the rendered/anchored turn UI, falling back to raw streaming. |
| `CORTEX_LOOP_STUDY_WINDOW` | Overrides the summarizer's context window. |
| `CORTEX_STUDY_REPS` | Rep count for `cortex study-eval` (dev/CI, not needed for normal use). `CORTEX_NAV_REPS` is a deprecated alias, still honored as a fallback. |
| `CORTEX_STUDY_PROBE_TIMEOUT` | Per-probe wall-clock cap, in seconds, for `cortex study-eval` — a thrashing probe fails fast instead of hanging the gate. Default `300`. |
| `CORTEX_HUGOT_ONNX` | Picks a specific ONNX variant for the local embedder. |
| `CORTEX_TEMPERATURE` | Pins sampling temperature for every request (mainly for deterministic eval runs); unset preserves each backend's own default. |
| `CORTEX_LLM_DEBUG` | Non-empty dumps every outbound request/response body to stderr — debugging only, will print secrets in headers if you look; don't leave it on. |
| `CORTEX_COMPAT_TIMEOUT_SEC` | Overrides the per-request HTTP timeout for every model call `cmd/cortex` makes — the coder turn, every subagent, the summarizer, and the shell-risk classifier — UNLESS the relevant `models.<role>.request_timeout_sec` is set explicitly (that always wins). Previously only reached `pkg/llm`'s OpenAI-compatible client; unified across the whole transport path in the same audit that added `network.compat_timeout_sec` (see above). |
| `NO_COLOR` | Disables ANSI color output. |
| `SUPACODE_SURFACE_ID`, `SUPACODE_SOCKET_PATH` | Set by the Supacode terminal, not by you. When `SUPACODE_SURFACE_ID` is present, the REPL and `cortex turn` report their lifecycle (session start/end, busy, awaiting input, compacting, idle, error, plus a turn-end notification carrying the reply) to Supacode's active-session sidebar as OSC 3008 sequences on the controlling terminal; `SUPACODE_SOCKET_PATH` adds the process id so a crashed session's badge clears (`internal/presence`). Absent, nothing is written. |
| `DISCORD_BOT_TOKEN`, `DISCORD_CHANNEL_ID`, `DISCORD_SESSION_ID` | Discord adapter (`cortex discord`). |
| `DISCORD_PROJECT` | Registered project the Discord bot binds to (CWD-implicit when unset); an unrecognized name fails `cortex discord` at startup with a fatal error. |

Not listed: `CORTEX_LOCAL_ONLY` exists in `pkg/llm` but currently has no
caller reachable from `cmd/cortex` — it is orphaned from a deleted eval
runner, not a working knob.

## See also

- [`README.md`](../README.md) — quick start and command reference.
- [`docs/thinking-models.md`](thinking-models.md) — the `thinking` field's
  effort vocabulary and per-dialect translation.
- [`docs/completion-roadmap.md`](completion-roadmap.md) — Track E1/E2 for
  why the role surface and curated fleet look the way they do.
- [`docs/context-architecture.md`](context-architecture.md) — the two-zone
  working-set design `context.*` configures the fractions of.
- [`docs/memory-tools.md`](memory-tools.md) — the model-driven memory tools
  the `limits.*` memory-index caps and the `scope` arg govern.
- [`docs/cross-source-learning.md`](cross-source-learning.md) — the user
  memory tier, its shadowing rules, and the cross-project promotion design.
- [`docs/journal.md`](journal.md) — the `attribution` writer-class the
  `attribution.*` receipts are written to, and its entry schema.
