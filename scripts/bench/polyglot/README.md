# Polyglot benchmark runner

Scores the cortex coding agent on the [Exercism polyglot benchmark set][repo] —
the exercise corpus Aider's polyglot benchmark uses. 225 exercises in six
languages, one fresh cortex session each. Go is the default.

**Scoring is deterministic.** The exercises ship unit tests, so an exercise
passes iff its language's test command exits 0 in its workdir. No LLM judges
anything, anywhere in this runner.

[repo]: https://github.com/Aider-AI/polyglot-benchmark

## Running it

```bash
./scripts/bench/polyglot/run.sh --only 3            # smoke test, minutes
./scripts/bench/polyglot/run.sh --exercise wordy,matrix
./scripts/bench/polyglot/run.sh --model qwen3.8-27b --timeout 15m
./scripts/bench/polyglot/run.sh                     # FULL Go slice — hours of GPU
./scripts/bench/polyglot/run.sh --lang python,rust --only 2
```

## Languages

| `--lang` | Exercises | Test command | Needs |
|---|---|---|---|
| `go` | 39 | `go test ./...` | Go |
| `python` | 34 | `python3 -m pytest -q` | Python 3, pytest |
| `cpp` | 26 | `cmake -S . -B build -DEXERCISM_RUN_ALL_TESTS=1 && cmake --build build` | CMake, a C++17 compiler |
| `rust` | 30 | `cargo test -- --include-ignored` | Rust |
| `javascript` | 49 | `npm test` | Node.js, npm, the test packages (below) |
| `java` | 47 | `./gradlew test --console=plain` | a JDK; Gradle downloads itself |

`--lang` takes one, a comma list, or `all`. A missing toolchain stops the run
before the first exercise.

**JavaScript packages.** Every exercise lists the same test packages, so they are
installed once and linked into each workdir. Copy any exercise's `package.json`
to `.cortex/bench/polyglot-js/`, and run your package manager's install there.

**Tests are switched on.** Exercism ships all but the first test disabled in
C++, Java, JavaScript and Rust. The runner enables them; otherwise solving one
case would pass.

## Checking the benchmark itself

```bash
./scripts/bench/polyglot/run.sh --lang go,python,cpp,rust --self-check   # about a minute, no model
```

Every reference solution must pass, and every untouched stub must fail. Run it on
a new machine, and after changing the corpus pin or a language's setup.

Three Go exercises (`counter`, `ledger`, `markdown`) pass untouched: two ask you
to refactor working code, and one is retired. They count in the total, as they do
on Aider's leaderboard; the report adds the rate without them.

**Checked so far (macOS):** Go, Python, C++ and Rust, all exercises. JavaScript
and Java are written but have not been run.

A full slice occupies the local GPU for a long time. Run it
deliberately, not as a side effect of iterating on the harness.

Flags (`--list` prints the corpus and exits):

| Flag | Default | Meaning |
|---|---|---|
| `--lang` | `go` | languages to run |
| `--self-check` | off | check the benchmark without a model |
| `--node-modules` | set by `run.sh` | the JavaScript test packages |
| `--only N` | all | first N exercises of each language, in name order |
| `--exercise a,b` | — | explicit names (`wordy`, or `rust/wordy` for one language), in the order given; overrides `--only` |
| `--model` | `qwen3.8-27b` | model id for the `code` role |
| `--study-model` | `study` | model id for the `study` role |
| `--window` | `131072` | context window, tokens |
| `--temperature` | `0` | sampling temperature |
| `--backend` / `--endpoint` | `litellm` / `http://chatterbox:4000` | where the model is served |
| `--key-env` / `--key-service` | — | where a remote backend's API key lives (env var / keychain service). Only the *name* is written to the workspace config and `run.json` — never the key |
| `--timeout` | `10m` | per-exercise budget for the cortex turn |
| `--test-timeout` | `2m` | per-exercise budget for the test command |
| `--backend-wait` | `20m` | how long to wait for the model server to come back before stopping |
| `--run-id` | UTC timestamp | run directory name |

## What one exercise run does

1. Stage a pristine copy of the exercise into `work/<name>/` (`work/<lang>/<name>/`
   for languages other than Go) — everything the template ships **except its
   dot-directories**: `.meta/` holds the reference solution, `.approaches/` and
   `.articles/` hold worked ones, and `.docs/` becomes the prompt instead.
2. Create `work/<name>/.cortex/` with a pinned `config.json`. This is what
   makes the session fresh *and* isolated: cortex resolves its workspace by
   walking up for the nearest `.cortex` dir, so without this it would find the
   cortex repo's own and inherit that project's config, sessions and memory.
   `CORTEX_HOME` is likewise redirected to a run-owned directory.
3. `cortex turn --json "<instructions + task frame>"` with `cmd.Dir` set to the
   workdir, under a wall-clock timeout.
4. Put back every file that isn't a solution file, so edited tests or build files
   can't decide the result (`test_files_changed` records them), then run the
   language's test command — the verdict.
5. Classify, then append the row to `results.jsonl` and fsync it.

## Output

Every run lands in the **durable benchmark store** — `$CORTEX_BENCH_HOME`, default
`~/.cortex/benchmarks` — at `runs/polyglot/<run-id>/`, outside any git working tree, and
is recorded in the store's `index.jsonl` (see [`docs/benchmarks.md`](../../../docs/benchmarks.md)).
An existing run id is refused, never overwritten; `--out` inside a repo or worktree is
refused unless `--ephemeral`. Tag A/B arms with `--label key=value` (repeatable).
A dirty tree under test also gets `source.patch` (`git diff HEAD`).

```
run.json          pinned model, temperature, cortex commit, polyglot commit, host, times
results.jsonl     one row per exercise, appended and fsynced as each finishes
transcripts/      <exercise>.jsonl (session transcript) + <exercise>.log (stdout/stderr)
work/<exercise>/  the workspace the agent actually edited, plus <lang>-test.out
cortex-home/      the run's isolated CORTEX_HOME
```

Rows are written **during** the run, never reconstructed afterwards: a run
killed halfway still leaves a complete record of everything that finished.

One row:

```json
{"exercise":"alphametics","lang":"go","pass":false,"tool_calls":14,"tokens_in":312840,
 "tokens_out":4120,"wall_ms":286110,"failure_class":"wrong_code",
 "transcript_path":"~/.cortex/benchmarks/runs/polyglot/20260806-120000/transcripts/alphametics.jsonl",
 "session_id":"20260806-120014","mutating_calls":3,"files_changed":1,
 "agent_turns":1,"verify_ms":740,"work_dir":"..."}
```

`tokens_in` / `tokens_out` / `agent_turns` are read from the metrics row cortex
itself writes at the end of a headless turn (`emitSessionMetrics`, into the
workspace's own journal) rather than re-derived here — the benchmark reports
what the harness actually billed.

A turn cut short at `--timeout` is interrupted (SIGINT, with a hard kill as
backstop) so it can close its transcript cleanly, but cortex only emits that
metrics row after a turn *completes* — so a timed-out exercise usually reports
zero tokens. Those rows are excluded from the summary's token totals and
medians, and the report says how many rows it covered, rather than averaging in
zeroes that would understate the real cost.

## Failure classes

Exactly one per non-passing exercise; passing rows carry `""`. Precedence runs
top to bottom — an attempt we cut short or that crashed is classified by how it
ended, not by what it managed to write first.

| Class | Meaning |
|---|---|
| `timeout` | the turn hit `--timeout` and was killed |
| `env_error` | the model server failed every attempt; not scored |
| `error` | the turn exited non-zero, reported an error, or the harness could not stage it |
| `chat_mode` | zero tool calls — the model answered in prose, touching nothing |
| `early_finalize` | tool calls, but zero net change to the solution files |
| `wrong_code` | the solution files changed and the tests still fail |

**`early_finalize`'s threshold is "zero solution files differ (sha256) from the
pristine stub", not "zero `write_file`/`edit_file` calls."** That is the
defensible line: an `edit_file` whose match failed, a `write_file` that rewrote
the stub byte-for-byte, and never attempting an edit at all are
indistinguishable from the exercise's point of view — in all three the agent
finalized with no work on disk. Counting attempted-but-landed-nothing calls as
work would mis-file those as `wrong_code` and hide the real failure. The
`mutating_calls` field is still recorded on every row, so the "tried and
failed" and "never tried" sub-cases stay separable in analysis.

A timed-out attempt is recorded as `pass: false` even if the tests happen to
pass afterwards: the run was not bounded, so the result is not comparable.

## When the model server goes away

A run takes hours, so the server may restart or be swapped out during it. The
runner checks that the model answers before starting. If a server failure touches
an exercise, even one cortex recovered from, that attempt is thrown away and the
exercise starts over once the model answers, up to three times (`attempts` on the
row). If it still can't finish, the row is `env_error`: an error in the store,
left out of the pass rate. If the model stays away for `--backend-wait`, the run
stops and keeps what it has.

## Pinning

`POLYGLOT_COMMIT` in `run.sh` pins the exercise corpus, and `run.sh` refuses to
run if the checkout is dirty. Bumping the pin changes the benchmark — results
are only comparable within one pin. The pin, the cortex commit (and whether its
tree was dirty), and the full model binding are all recorded in `run.json`.

## Layout

`run.sh` owns reproducibility (pin the corpus, build the binaries). The Go
driver owns the run: `languages.go` (what differs per language),
`selfcheck.go`, `exercise.go` (corpus, staging, prompt), `classify.go`
(evidence → one failure class), `sink.go` (`results.jsonl`, `run.json`, the
report), `main.go` (flags and the per-exercise loop). It is a standalone
`package main` — nothing here is imported by `cmd/cortex`.
