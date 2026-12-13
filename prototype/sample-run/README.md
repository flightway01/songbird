# Sample run (real, 12 December 2026)

One real run of the prototype, start to finish. Nothing here is invented or tidied; machine-specific
paths were replaced with `/path/to/...`.

## Setup

- **Machine:** one Apple M1 Pro laptop, 16 GB memory, models served by Ollama.
- **Models:** `qwen3.5:9b` and `llama3.2:3b`, both local. No frontier model was scored (no API key).
- **Repos:** a copy of the open-source Mesh LLM project (3,136 files) and the old Songbird site (98 files).
- **Tasks:** 48 built (8 per repo and task kind); 4 per cell were scored, so 24 per model.
- **Pass bar:** 80% with at least 4 graded tasks.

## What happened

| | `qwen3.5:9b` | `llama3.2:3b` |
|---|---|---|
| Tasks passed | 7 of 24 | 3 of 24 |
| Timed out at 2 minutes | 13 | 0 |
| Time for all 24 | about 33 minutes | 25 seconds |

- **No cell reached the pass bar.** The best was research tasks on the Songbird site: 3 of 4 for `qwen3.5:9b`.
- **Review ("verify") tasks:** 0 of 16 across both models. Every `qwen3.5:9b` attempt timed out.
- **`qwen3.5:9b` was scored twice** and gave the same counts both times (7 passed, 13 timeouts). During the
  first pass the laptop also slept for part of the run (macOS power log), which inflated five of the
  recorded times (`score.first-attempt.log`); the second pass ran with sleep blocked
  (`score.qwen-rerun.log`). Its results are the ones in `status.json` and `table.txt`.
- **Mapping:** the mapper model wrote a profile for the small repo. For the large one it did not produce a
  valid profile within its budget, so that repo kept its static facts only (`map.log`). The model's replies
  were not logged, so the cause is unknown.

## What the router did with that

- **Local models only** (`table.txt`): with nothing passing and no frontier model configured, every row falls
  back to the best-scoring local model and the reason says so.
- **Frontier model configured, no key** (`frontier-variant/`, `run-notes/frontier-variant.txt`): every row
  escalates to the frontier model, with `frontier not scored (no key)` in the reason.
- **Live request** (`live.headers`, `live.json`, `routes.log`): one request through `songbird route`
  returned `200` from `qwen3.5:9b`, with the model and reason in the reply headers. `routes.log` has two
  lines: the first is a second check sent by the reviewer against the same state dir; the second is this one.
- **Frontier configured, no key, live** (`route-502-no-key.txt`): the reviewer's request was routed to the
  frontier model and returned `502` naming the missing key. The router did not quietly switch model.

## Weaknesses this run exposed

- **Fallback to a model that passed nothing.** In the review cells both models scored 0 of 4, and the
  fallback still picked `qwen3.5:9b` (first in config order), which had timed out on all of them.
- **Speed is not scored.** A model that answers correctly in 90 seconds counts the same as one that takes 2.
- **Four tasks per cell is too few.** One answer moves a score by 25 points.
- **Keyword classification misses.** Two misses happened in this run:
  - *Wrong repo (fixed afterwards).* `explain "add a retry with backoff to callModel in runner/lib/models.mjs"`
    picked the Mesh LLM repo, because plain words in the request ("retry", "with", "backoff") are also
    symbol names there; they outscored the real path match (`explain.before-classifier-fix.txt`). After
    this run, `src/classify.mjs` was changed so only identifier-shaped words (camelCase, snake_case, digits,
    PascalCase) count as symbols, and hyphenated words can match directory names. New cases in
    `test/classify.test.mjs` cover both. Re-running the same three requests with the fix gave the right
    repos (`explain.txt`). The table and scores were not affected.
  - *Wrong kind (not fixed).* The live request "what does ollamaBase do? Answer in two sentences." was
    classified as build, not research: "what does" is not in the keyword list and the message does not
    end with "?". Also, `explain "where is the peer table pruned?"` matches neither repo even with the fix,
    although the Mesh LLM code is full of peer handling.
- **This hardware cannot show local models winning.** That needs stronger machines or a rented endpoint.

## Files

| File | What it is |
|---|---|
| `status.json` | Per-model totals (qwen from the second pass, llama from the first) |
| `table.json` | Routing table, local models only |
| `routes.log` | Router log from the live request (two lines, see above) |
| `frontier-variant/` | Config and `table.json` with a frontier model configured and no key |
| `run-notes/songbird.config.json` | The config used (paths replaced) |
| `run-notes/map.log` | Output of `songbird map` |
| `run-notes/score.first-attempt.log` | First scoring pass: both models, plus the summary grid |
| `run-notes/score.qwen-rerun.log` | Second pass of `qwen3.5:9b` alone |
| `run-notes/table.txt` | `songbird table`, local models only |
| `run-notes/frontier-variant.txt` | `songbird table` and two `explain` calls with the frontier configured |
| `run-notes/explain.before-classifier-fix.txt` | Three `explain` calls as first run |
| `run-notes/explain.txt` | The same three calls after the classifier fix |
| `run-notes/live.headers`, `run-notes/live.json`, `run-notes/route.out` | The live request and server start line |
| `run-notes/route-502-no-key.txt` | Reply to a live request when the frontier model has no key |

`map.json`, `eval.json` and the raw answers (`results.jsonl`) are left out because they contain excerpts
of the two repos' code; they stay in the original run folder.
