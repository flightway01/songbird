# Songbird (prototype)

Songbird is a model router that knows your code. It reads your company's repos, builds small
auto-graded tests from that code, finds out which local models can do which kind of work in which
repo, and then serves an OpenAI-compatible endpoint that sends each request to the cheapest model
that has proven it can handle that kind of request in that repo. If none has, the request goes to the
frontier model you configured. Every routing decision is logged with a plain-English reason.

Zero npm dependencies. Node 22 or later (tested on Node 26).

## Setup

```sh
cp songbird.config.example.json songbird.config.json   # edit repos and models
```

`songbird.config.json` lists the repos (absolute paths) and the models. **Local models are tried in the
order they are listed**, so put the cheapest first. All state goes into `.songbird/` in the current
directory (`--state <dir>` to change it). Repos are only read, never written.

## The four steps

```sh
node bin/songbird.mjs map       # 1. profile each repo           -> .songbird/map.json
node bin/songbird.mjs eval      # 2. build tasks from the code   -> .songbird/eval.json
node bin/songbird.mjs score     # 3. run every model on them     -> .songbird/results.jsonl, status.json
node bin/songbird.mjs table     #    turn scores into routes     -> .songbird/table.json
node bin/songbird.mjs route --port 9338   # 4. serve http://127.0.0.1:9338/v1
```

Useful while trying it out:

```sh
node bin/songbird.mjs score --models qwen3.5:9b --limit 4   # one model, 4 tasks per cell
node bin/songbird.mjs explain "where is the peer table pruned?"   # show the route, call nothing
node bin/songbird.mjs explain "add a retry" --repo web-app --task build
```

Point any OpenAI-compatible client at `http://127.0.0.1:9338/v1` with model `songbird`. To skip guessing,
send headers `x-songbird-repo: <repo name>` and/or `x-songbird-task: build|verify|research` (or put
`"metadata": {"repo": "..."}` in the body). Replies carry `x-songbird-model` and `x-songbird-reason`
headers and a `songbird: {repo, kind, model, reason}` object; each request adds a line to
`.songbird/routes.log`. If the chosen model fails you get a 502 naming it; Songbird never silently
switches to a different model.

### What each step does

- **map**: lists files (git ls-files, or a walk; skips `node_modules`, `dist`, `target`, lockfiles,
  binaries, files over 200 KB and minified files), counts languages, finds test commands and symbols.
  Then the `mapper` model may read up to 6 files and writes a short profile. If it fails, the repo keeps
  its static facts and `profile_source` is `"static"`.
- **eval**: three task kinds per repo, built from real code and graded automatically:
  - *build*: a 30-line excerpt with one line removed; the model must write that line exactly.
  - *verify*: a 30-line excerpt with one operator flipped (`==`/`!=`, `<`/`<=`, `&&`/`||`, ...); the model
    must name the line.
  - *research*: "which of these 8 files defines `symbol`?"; the model must give the letter.
- **score**: probes each model first. A model that cannot be reached is marked `not_run` with the error
  and left out of the table. A timeout or error on one task counts as a failed task with the error kept.
- **table**: a model passes a (repo, kind) cell with at least `minGraded` graded tasks and a pass rate of
  at least `passBar`. The route is the first passing local model, else the frontier model. If no
  frontier model is configured, the best-scoring local model is used and the reason says so.

## Adding a rented model or a Mesh LLM endpoint

Any OpenAI-compatible service is one more `"openai"` entry. A key, if needed, is read from the env var you
name in `apiKeyEnv` (never put keys in the config):

```json
{"id": "rented-coder", "kind": "openai", "baseUrl": "https://api.example.com/v1", "model": "coder-large", "where": "local", "apiKeyEnv": "EXAMPLE_API_KEY"}
```

A Mesh LLM endpoint is the same thing:

```json
{"id": "mesh", "kind": "openai", "baseUrl": "http://localhost:9337/v1", "model": "mesh", "where": "local"}
```

`"where": "local"` means "try this before the frontier". Put it in the list where it belongs in cost
order. Optional per-model fields: `maxTokens` (default 8192 for openai kind, so thinking models are
not cut off), `reasoningEffort` (sent as `reasoning_effort`), `timeoutMs`.

The frontier entry uses `"kind": "anthropic"` and reads its key from `ANTHROPIC_API_KEY` (or the env var
named in `apiKeyEnv`). It calls the Messages API (`anthropic-version: 2026-10-21`, model
`claude-opus-5-5`, no sampling parameters, text blocks only).

## Honest status

- The three task kinds are **small proxies** for real work. Nothing is compiled, built or tested in a
  sandbox yet; passing "fill the missing line" is not the same as shipping a feature.
- The **Anthropic client has only been tested against a fake server** in `test/`. It has never been run
  against the real API (no key was available). Server-side refusal fallbacks are not enabled, because
  the router must not switch models silently; a refusal comes back as `finish_reason: content_filter`.
- **Streaming is not supported**; `stream: true` gets a 400.
- **Classification is keyword-based**: repo by matching paths, file names, symbols and repo names against
  the map; task kind by a few keyword rules. It will misroute vague requests; send the headers when you can.
- Small cells give noisy numbers. With 4 tasks per cell one lucky answer moves a model 25 points.
- Not resume-safe: re-running `score` for a model replaces that model's previous answers.

## A real run

`sample-run/` holds the outputs of one real run on a laptop with two small local models: 7 of 24 and 3 of 24
tasks passed, no cell reached the pass bar, and the run exposed several weaknesses. Read
`sample-run/README.md` before trusting any number this prototype prints.

- Local thinking models are slow here: qwen3.5:9b took 20-70 s per task and hit the 120 s timeout on 13 of
  24 tasks (every verify task). Those count as failures, which is honest for this timeout but says as
  much about speed as about skill.
- Keep the machine awake during `score` (`caffeinate -i` on macOS). A sleeping laptop makes the
  timeout fire after the wake, and the run measures the sleep instead of the model.

## Tests

```sh
npm test
```

Uses a fake model server; no network, no real models.
