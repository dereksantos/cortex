# Aider polyglot, Go slice: qwen3.8-27b, 36 of 39

The first full Go slice since the `early_finalize` fix (7074732), asked for in
[#95](https://github.com/dereksantos/cortex/issues/95).

| | |
|---|---|
| Date | 2026-10-20 |
| Run id | `multi-model-v1-20261020-032639-qwen3.8-27b-solo` (bench `polyglot`) |
| Cortex commit | `ccf1efa` (branch `feat/partner`, not `main`) |
| Model | `qwen3.8-27b` on chatterbox (RTX 3090), window 131072, temperature 0 |
| Corpus | polyglot-benchmark `7e0611e`, 39 Go exercises |
| Limits | 10 min per turn; up to 2 rounds |

| Result | |
|---|---|
| Passed | **36/39 (92%)**, all in round 1, so pass@1 is also 36/39 |
| Failed | 3, all `timeout`: `connect`, `markdown`, `robot-simulator` |
| `early_finalize` failures | 0 |
| Median per exercise | 54,900 tokens in, 6,160 out, 7 tool calls, 137 s |

## Reading it

- **Three exercises pass without any work** (`counter`, `ledger`, `markdown`),
  found later by the runner's `--self-check`. Two of them are in the 36, so on
  the 36 exercises that test something the score is **34/36 (94%)**.
- **The answers weren't leaked.** Three exercises shipped worked solutions in
  `.approaches/`, which the runner then copied. The transcripts show the folder
  being listed and never opened, and no test file was changed. The runner now
  leaves such folders out and restores the tests before scoring.

- The August smoke runs (1/3 and 0/3) failed on `early_finalize`; this run has
  none. They used a different model (qwen3-coder), so this doesn't show how much
  of the change is the fix.
- One run, one model: no variance estimate. The paired arm of the same suite,
  which adds a reasoner model, also scored 36/39 but timed out on a partly
  different set (`ledger`, `robot-simulator`, `two-bucket`).
- Not comparable with Aider's leaderboard, which covers six languages and
  allows a second try with test feedback.

Source: `~/.cortex/benchmarks/runs/polyglot/<run-id>/results.jsonl`.
