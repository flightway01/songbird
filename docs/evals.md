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

## Two ways to ask: one-shot and loop

Every task can be asked two ways (`mode`), and the two are scored apart and never pooled.

- **oneshot**: the code the task needs is in the prompt and the model gives one reply, as above.
- **loop**: the code is not in the prompt. The model gets tools over the task's tree and works in steps, as a
  coding tool does. Research gets read-only tools: `list_files`, `read_file` (with a line range) and `search`
  (a fixed string, or a regular expression with `regex: true`); same question, same options, same
  `ANSWER: X` grading. Build and verify also get `write_file`, `replace_in_file` and `run_tests`. A build
  task starts from the file with the body removed (a TODO marker), not from the grader's stub. When the model
  stops, the engine runs the repo's tests on the file as the model left it; that is the grade, whatever the
  model says. A file left unchanged is `no-edit`.

The engine drives the loop itself with OpenAI-style tool calls. The file tools are carried out by the engine,
not by a shell: paths are relative to the task's snapshot and confined to it (`os.Root`: absolute paths, `..`
and symlinks that lead out are refused), output is capped (400 lines a read, 80 search hits, 300 listed
files), and only the file the task is about can be changed, in memory. `run_tests` is the only tool that
runs code: in a throwaway sandboxed copy, through the same runner and time cap as grading. There is no shell
tool.

Limits per attempt, in `run.loop` and per model (`models[].loop`, `frontier.loop`): `max_steps` (replies;
default 12), `max_tokens` (prompt and completion over the whole loop; default 64000) and `max_time` (wall
time, tools included; default 10m). Recorded per attempt: mode, steps, tool calls by name, tokens over the
loop, model time and loop time. New failure reasons: `out-of-steps`, `out-of-tokens`, `loop-timed-out`,
`no-edit`, and `bad-tool-call`: a call to a tool that does not exist, with arguments that are not a JSON
object, or written as JSON text instead of through the tool interface. The model is told once what went
wrong and may go on; the second such call ends the attempt. A build or verify loop that ends early is still
graded on its file: a fix that passes the tests passes.

**Questions one search answers.** A research question is dropped from loop mode (kept for one-shot) when a
single search for its subject answers it without reading code: some line in the repo names both the subject
and the right option, and no line names the subject and a wrong one (in Go, an assertion such as
`var _ Store = (*memStore)(nil)` is the usual case). `eval build` counts them under
`research (loop mode): one search for the subject answers it`. Other questions still need the model to find
the subject, read the candidates and decide.

**Options that name files.** The one-shot option labels name each function's file (`` `walkList` in
src/walk.mjs ``). On the prototype, 22 of 40 questions could be answered from that alone: the right option was
the only one in the file the question names. `eval build` counts them under
`research (one-shot, kept): the option labels' file names give the answer`; they are kept so one-shot scores
stay comparable with earlier runs. Loop-mode options are bare names, so the model has to find each one.

Each loop attempt's whole conversation is kept with its result (`transcript`, data directory only, never
logged), so failures can be read.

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
- **Also refused:** setuid programs such as `/bin/ps`. Tests that use them fail in the sandbox, and their
  units are skipped. (This repo's `internal/pool/agent` reaping test used `ps`; it now checks the process
  without it, and that package's units produce tasks with `allow_loopback`, since its tests start local
  servers.)
- **Not guaranteed:** reads elsewhere on the machine (system files, other users' readable files) are
  allowed; CPU and memory are not limited; a process that leaves the process group can outlive the
  timeout; `sandbox-exec` is deprecated by Apple, though still shipped.

A baseline that fails is run again with loopback allowed (the repo's own unmodified code only), so the
skip says whether the tests need network access or really fail. A repo whose tests start local servers can
set `allow_loopback: true` for itself; that also lets model-written code reach other services on the machine.

A fault of the engine itself (a relative data directory, a profile the sandbox refused, a missing
toolchain, a failed copy) stops the command with an error; it is never counted as failing tests.

**Build cache.** Each snapshot has one warm Go build cache, written only by baseline runs of the repo's own
unmodified code. Every other run gets a copy-on-write clone of it and the clone is deleted afterwards, so a
model-written run cannot poison a cache a later run trusts. Runs use `-trimpath`, so the throwaway copy's
directory is not part of the cache keys and the warm cache is actually reused. Each run of changed code is
limited to five times the clean tree's warm test time plus 20 s (never more than `test_timeout`), so a
stub or mutant that makes the tests hang costs seconds, not the full timeout.

**Sleep.** If the wall clock moves more than 5 s further than the monotonic clock during a model call or a
test run, the machine slept: the attempt is thrown away, run again (up to three times) and counted in the
result's `slept` field.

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

The table is version 2 and also has wildcard rows, for requests it has no exact row for:

| Row | Chosen when the request has | A model must clear the bars |
|---|---|---|
| `(repo, *)` | a known repo and no task | in every kind that repo has tasks for; the evidence names the kind that held the best model back |
| `(*, kind)` | a task, and an unknown or missing repo, or a repo with no row for it | on tasks and passes summed across repos, interval on the pooled counts; the evidence says "pooled across N repos" |
| `(*, *)` | nothing the rows above answer | pooled across repos, in every kind |

The gateway's lookup order and the `table_row` field in its route record are described in
[architecture](architecture.md#routing-in-phase-1). `*` is refused as a repo name in both configs.

The table's backend and model names must match names in the gateway's config: the gateway applies a row
only when its target is one the matched rule already allows, so a table chooses among allowed targets and
never adds one. `--gateway-config` checks the table with the gateway's own loader before writing it.

**Mode.** `bars.mode` (default `loop`) says which mode's results decide a cell; the evidence names the mode
(`small passed 17 of 20 research tasks in loop mode (...)`). With too few results in that mode the evidence
says so and the cell goes to the frontier target, even when the other mode has results. `eval run` and
`eval compare` take `--mode`, defaulting to `bars.mode`. In loop mode the time measured against the kind's
budget is the whole loop.

**Cut-off answers.** A reply that ended on the output or context limit (finish reason `length`) with
nothing gradable in it is `cut-off`, not `no-code`: it measures the limit, not the model. `scores` lists it
with the other failure reasons; a cell whose failures are mostly cut-offs says so in its evidence
(`12 of 17 failures were cut off by the output limit; raise max_tokens or context before trusting this`);
and `eval run` warns at the end when more than a quarter of a model's answers were cut off. `max_tokens`
and `timeout` can be set per model (and on `frontier`), over the run-wide values. A complete answer that is
wrong is the model's failure even when it ended on the limit.

## The held-back comparison

`songbird eval compare --gateway-config FILE` is what the routing phase is judged by. On the held-back set
(never used to build the table), each task is answered two ways:

- **routed**: through the gateway endpoint as model `songbird` with the `x-songbird-repo` and
  `x-songbird-task` hints; where it went is read from the response's `x-songbird-backend` and
  `x-songbird-model` headers;
- **frontier only**: straight to the frontier target (`frontier.endpoint` and `frontier.call`, by default
  the first endpoint as `<backend>/<model>`).

When the routed answer came from the frontier target itself, the task is run once and counted for both arms.
Both arms are graded the same way. Per repo × kind and overall, the report gives tasks, each arm's pass rate
with its Wilson interval, the paired counts (both passed, routed only, frontier only, neither), the
difference in pass rate (routed minus frontier) with a 95% interval, median model time, tokens, cost each way
and the saving, and the share of tasks served by own machines.

The two arms answer the same tasks, so the difference is paired. Its interval is Newcombe's hybrid score
interval for paired proportions (1998, method 10): Wilson limits for each arm, combined through the phi
correlation of the paired outcomes. It stays inside [-1, 1] and holds up at small counts and at rates near 0
or 1, where the textbook Wald interval does not. With few tasks the intervals are wide and the report says so.

Costs are tokens times the prices in the gateway config (`backends[].prices`, per million tokens). Models on
`where: own` backends cost 0 unless priced; an answer from a model with no price is counted as unpriced and
adds 0. Routed requests use the run-wide `max_tokens` and `timeout` (the gateway chooses the model);
the frontier arm uses the frontier's.

The human table goes to stdout; `--out FILE` writes the same numbers as JSON, with each repo's commit and the
routing table's generated time. Answers are kept under `DATA_DIR/compare/`, so an interrupted compare picks
up where it stopped; `--fresh` asks everything again.

## Privacy

The company's code excerpts, prompts and model replies stay in the data directory (mode 0700). Logs carry
task ids, pass or fail and reasons, never code or replies.
