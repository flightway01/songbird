# Evals engine (Phase 3)

The evals engine tests every model the company can reach on the company's own code and writes the
gateway's routing table from the results. Code: `internal/evals/...`. Command: `songbird eval`. Config:
[`songbird-evals.example.yaml`](../songbird-evals.example.yaml), separate from the gateway's.

## Tasks

Three kinds, each verified before it is kept and graded without string comparison of code.

| Kind | What the model gets | Graded by | Kept only if |
|---|---|---|---|
| build | A file with one tested function's body removed | Splicing its function in and running the repo's tests | The tests pass on the clean tree and fail with the body stubbed (a stub that compiles) |
| verify | A file with one small bug planted in a named function | Splicing its fix in and running the tests | The tests fail with the bug in, and not because the code no longer compiles |
| research | A multiple-choice question about the code, with the code it needs | The letter chosen | The answer, computed from the syntax tree, is the only option that satisfies the question |

Research tasks are a **proxy**: they test reading code, not understanding a codebase.

Tasks come from the committed tree at `HEAD`, never from uncommitted files. A task id derives from the
commit, the unit, the seed and the kind; the same commit and seed give the same tasks. Each task goes to a
tuning set or a held-back set by its id. Nothing is tuned on the held-back set; it exists for Phase 4's
final check.

## Languages

One adapter per language behind `lang.Adapter`: find units, stub, mutate, splice, name the test command,
index the code for research questions.

- **Go:** `go/ast`. Units are functions and methods in packages with tests. Tests: `go test` on the unit's
  package, offline (`GOFLAGS=-mod=readonly`, `GOPROXY=off`, module cache read-only).
- **Node:** plain ES modules tested with `node --test`. A deliberately small tokenizer finds top-level and
  exported functions; anything it cannot read safely (and any function whose closing brace is not at
  column 0) is skipped and counted. Tests: the test files that import the unit's file, directly or not.

## Running untrusted code

Model output is untrusted. Every test run happens in a throwaway copy of the snapshot (copy-on-write where
the file system allows), with a private temp directory and build cache, a clean environment (no inherited
variables), a wall-clock timeout that kills the whole process group, and an output cap.

On macOS the runner adds `sandbox-exec`:

- **Guaranteed by the kernel:** no network at all (loopback included, unless `allow_loopback` is set);
  writes only inside the throwaway copy; no reads of the user's home directory except the toolchain and
  module cache.
- **Not guaranteed:** reads elsewhere on the machine (system files, other users' readable files) are
  allowed; CPU and memory are not limited; a process that leaves the process group can outlive the
  timeout; `sandbox-exec` is deprecated by Apple, though still shipped.

Linux isolation (namespaces or containers) is a later phase. Until then Linux has only
`--unsafe-no-sandbox`, which prints a warning.

## Scores and the routing table

Per repo × kind × model: tasks run, passed, pass rate with a 95% Wilson interval, median and 90th
percentile model time, tokens.

`songbird eval table` picks, per repo × kind, the first own or rented model in the configured order that
ran at least `min_tasks` tasks, passed at least `pass_rate` of them with the interval's low end at least
`lower_bound`, and has a median time within the kind's budget. Otherwise the frontier target. A model that
passed nothing is never chosen. The evidence says what was measured, for example
`no local model passed: best was small at 3 of 20 build tasks (...); using the frontier model`.

The table's backend and model names must match names in the gateway's config: the gateway applies a cell
only when its target is one the matched rule already allows, so a table chooses among allowed targets and
never adds one. `--gateway-config` checks the table with the gateway's own loader before writing it.

## Privacy

The company's code excerpts, prompts and model replies stay in the data directory (mode 0700). Logs carry
task ids, pass or fail and reasons, never code or replies.
