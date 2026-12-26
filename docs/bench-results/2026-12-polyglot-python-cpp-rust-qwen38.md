# Aider polyglot, Python, C++ and Rust: qwen3.8-27b, 83 of 90

Every exercise in three more languages, with the settings of the
[October Go run](2026-10-polyglot-go-qwen38.md): same model, window, temperature
and 10-minute limit.

| Language | Passed | Not passed | Median per exercise |
|---|---|---|---|
| Python | **33/34 (97%)** | 1 timeout | 84 s, 43k tokens in, 3.5k out |
| C++ | **26/26 (100%)** | — | 58 s, 55k in, 2.2k out |
| Rust | **24/30 (80%)** | 5 timeouts, 1 wrong answer | 179 s, 62k in, 8.5k out |
| **All three** | **83/90 (92%)** | 6 timeouts, 1 wrong answer | |

- **Timeouts:** Python `connect`; Rust `bowling`, `decimal`,
  `doubly-linked-list`, `variable-length-quantity`, `xorcism`.
- **Wrong answer:** Rust `react`.

| | |
|---|---|
| Date | 2026-12-26 |
| Runs | bench `polyglot`, label `batch=full-qwen38-20261226` (12 runs) |
| Cortex commit | `0a85df6` for the first Rust batch, then `e877f97` (they differ only in the runner) |
| Model | `qwen3.8-27b` on chatterbox (RTX 3090), window 131072, temperature 0 |
| Corpus | polyglot-benchmark `7e0611e` |

## Reading it

- **Time, not correctness, cost the most.** Six of the seven misses hit the
  10-minute limit. That limit depends on this GPU's speed, so another machine
  could score differently with the same model.
- **One run each, so expect some noise.** An earlier Rust attempt was interrupted,
  but reached two of these exercises: there `bowling` passed and `book-store`
  timed out, the reverse of this run. Read Rust as roughly 80%, give or take a
  few exercises.
- **Go beside it, not added to it.** Go scored 36/39 in October on an older
  Cortex commit.
- **Not an Aider leaderboard score.** That needs all six languages, and Aider
  gives the model a second try with the test output. JavaScript and Java haven't
  been run.

## The model server kept being killed

Chatterbox ran out of memory again and again, and the kernel killed the model
server 22 times over the day's runs. The server's own prompt cache, which has no
limit set, grew to about 15 GB of system memory under this load.

No score above comes from an interrupted attempt. The runner detects one, waits
for the server, and starts the exercise over. That happened to 13 exercises.
`react` was interrupted three times and rerun at the end.

The first attempt at this run predates that handling and scored 25 exercises as
failures in 0.2 s each. It and a C++ run are labeled `invalid` in the store.

## Checks

- Before any model ran, every reference solution passed and every untouched stub
  failed, in all three languages (`--self-check`).
- Every pass has test output showing its tests ran, with none skipped.
- No test file was edited.
