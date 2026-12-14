# Architecture

Songbird is a self-hosted service that gives a company one endpoint for its AI coding tools. It tests every
model the company can reach on the company's own code, then sends each request to a model that passed: on the
company's own machines first, on a frontier model when they fall short. Every route has a recorded reason.

Sections marked *planned* describe intent, not code. [roadmap.md](roadmap.md) says what exists.
[decisions.md](decisions.md) says why things are the way they are.

## Parts

```
Company machines ── each runs the agent ── connects outward ──▶ Coordinator
                                                                     │
Dev tools ──▶ Gateway ───────────────────────────────────────────────┴──▶ pooled machines · rented · frontier
                 ▲
        Evals decide what the gateway routes where, and what the pool keeps loaded
```

| Part | What it does | Phase |
|---|---|---|
| Gateway | The single endpoint dev tools call. Checks the key, picks a backend, relays, records why. | 1 |
| Coordinator | Enrols machines an admin approves, tracks their health, decides which machine loads which model. | 2 |
| Agent | Runs on each pooled machine. Reports hardware, fetches models from the company's store, serves them. | 2 |
| Evals | Build checkable tasks from the company's repos and score every reachable model on them. | 3 |
| Router | Turns eval results into routing and placement. | 4 |
| Console | Admin screens. | 6 |

All server-side parts ship in one Go binary, `songbird`, with a subcommand per role.

## Principles

1. **Code stays inside.** Songbird runs in the customer's network. No prompt or completion is stored or logged
   unless the customer turns that on.
2. **No silent switching.** Every response names the backend and model that answered, and why.
3. **Evidence before preference.** A local model is used only where it passed on this company's code. Until
   evals exist (Phase 3), routing follows a written policy and says so in the reason.
4. **Route per task, not per message.** A decision should hold for a conversation.
5. **Machines connect outward.** No inbound ports on laptops, no peer-to-peer.
6. **Safe when left at defaults.** Listens on loopback, refuses plain HTTP on a network address, stores keys
   hashed, takes secrets by reference, logs the minimum.
7. **Few dependencies.** Standard library first; every added module is listed in decisions.md.

## Repository layout

| Path | Contents |
|---|---|
| `cmd/songbird` | The binary's entry point |
| `internal/cli` | Subcommand dispatch |
| `internal/config` | Config file loading and validation |
| `internal/store` | Storage interface, SQLite implementation, migrations |
| `internal/keys` | API key creation, hashing, verification |
| `internal/gateway` | HTTP server, middleware, the two inbound APIs |
| `internal/backend` | Outbound clients, one per backend kind |
| `internal/translate` | Conversion between the two protocols, requests, responses and streams |
| `internal/routing` | Policy, routing table, decisions and reasons |
| `internal/record` | The per-request route record |
| `internal/report` | `songbird report`: usage, speed and cost read from the route record |
| `internal/audit` | The hash-chained audit log of admin actions |
| `docs/` | This file, the roadmap, decisions |
| `prototype/` | The first single-laptop version and its real run. Reference only. |
| `site/` | The public one-page site |

## Gateway (Phase 1)

### Request path

1. **Accept.** Enforce body size and header timeouts. Assign a request id.
2. **Authenticate.** An API key in `Authorization: Bearer` or `x-api-key`. Everything except the two health endpoints needs one.
3. **Read the request.** Which protocol, which model name was asked for, streaming or not, and two optional
   hints: `x-songbird-repo` and `x-songbird-task` (`build`, `verify` or `research`). A key can carry a default repo.
   Both hints are claims by the client and are untrusted, except that a key created with `--repo-locked` may
   not name any repo but its own (another is refused with 403). Without the headers, the gateway works out the
   repo from paths and remotes in the system prompt and first message (`repos:`) and the task kind from
   `classify.rules`; see [routing.md](routing.md).
4. **Decide.** The router returns a decision: an ordered list of targets (backend + model), the rule that
   matched, and a reason in plain words. A conversation stays on the target its first routed request went to
   while the rule still allows it ([routing.md](routing.md), "Conversation").
5. **Relay.** Same protocol on both sides: pass the request through, changing only the model name. Different
   protocols: translate request, response and stream.
6. **Record.** One structured line per request. No content.

### Inbound API

| Endpoint | Style | Notes |
|---|---|---|
| `POST /v1/chat/completions` | OpenAI | Streaming and not, tool calls |
| `POST /v1/messages` | Anthropic | Streaming and not, tool use |
| `POST /v1/messages/count_tokens` | Anthropic | Passed through when the route lands on an Anthropic-style backend; otherwise a local estimate from the request size (about four bytes a token, images at a flat rate), flagged with `x-songbird-estimate: true`. No backend is contacted for an estimate. |
| `GET /v1/models` | Both | The virtual model plus what the key may address directly |
| `GET /healthz` | | Process is up. No key needed. |
| `GET /readyz` | | Storage reachable and config loaded. No key needed; says only ready or not. |

Errors are shaped for the protocol the client spoke, so its own error handling works.

The model name a client sends selects behaviour:

| Name | Meaning |
|---|---|
| `songbird` | Let the router decide |
| `<backend>/<model>` | Address a backend directly, if `routing.allow_direct` is on (one switch for the whole gateway, not per key) |
| anything else | Matched against route rules; no match is an error, not a guess |

### Response headers

`x-songbird-request-id`, `x-songbird-backend`, `x-songbird-model`, `x-songbird-rule`, `x-songbird-reason`.
They are set before the first byte of the body, streamed or not. `x-songbird-affinity` (`new`, `kept` or
`moved`) is set when conversation affinity applied.

Also, when they apply: `x-songbird-adjusted` lists, comma-separated, the fields dropped to translate the
request (and, for an answer that is not streamed, the answer); `x-songbird-estimate: true` marks a token
count the gateway estimated; `x-songbird-upstream-request-id` carries the backend's own request id.

### Backends

| Kind | Talks to |
|---|---|
| `openai` | Any OpenAI-style endpoint: llama.cpp, Ollama, vLLM, a rented service, an endpoint the customer already runs |
| `anthropic` | An Anthropic-style Messages endpoint |
| `pool` *(planned, Phase 2)* | The coordinator's machines |

Each backend has an id, a kind, a base URL, the models it serves, where it runs (`own`, `rented` or
`frontier`), and an optional credential named by environment variable or file path. Backends come only from
config; nothing in a client request can name a URL. A backend may also list `prices` per model
(`input_per_mtok`, `output_per_mtok`, per million tokens, never negative); the gateway does not use them to
route, and `songbird eval compare` uses them to cost each way of answering. A model on an `own` backend with
no price costs 0, and the comparison says so.

### Relay matrix

| Client speaks | Backend speaks | What the gateway does |
|---|---|---|
| OpenAI | OpenAI | Pass through. Unknown fields survive. |
| Anthropic | Anthropic | Pass through, including version and beta headers and reasoning blocks, untouched. |
| OpenAI | Anthropic | Translate. Reasoning blocks cannot travel back through an OpenAI-style client, so they are dropped. |
| Anthropic | OpenAI | Translate. Reasoning blocks in the history are dropped on the way out. |

Translation covers text, system prompts, images, tool definitions, tool calls and results, stop reasons, usage
counts, and the streaming event formats. What cannot be translated faithfully is refused with a clear error,
not approximated silently.

Each part of a request is translated, adjusted or refused:

- **Adjusted** means dropped and listed in `x-songbird-adjusted` and the route record, never silently: for
  example sampling settings an Anthropic-style backend's API version rejects (a per-backend `sampling`
  switch), `top_k` and cache markers toward OpenAI-style backends, reasoning blocks in the history, and
  reasoning text in an answer (no reasoning block is invented). The rule: a part is adjusted when it only tunes
  how the vendor's server manages the conversation (`context_management`, cache markers and their scope,
  `metadata`, thinking settings and display, `anthropic-beta` flags), and refused only when dropping it would
  change what the answer means or leave the client waiting for something that cannot come. Effort becomes
  `reasoning_effort` unless the backend's `reasoning_effort: drop` (the default for `where: own`, since some
  local servers refuse it for models that do not reason). A mid-conversation system message that arrives
  while tool calls await their results is placed after those results. Parts dropped from an answer after a stream
  has started can no longer go in a header; they are in the route record. The names listed come from a fixed
  vocabulary built into the gateway; a part it does not know is listed as `unknown_field` or `unknown_block`,
  so no text chosen by a client or a backend reaches the header or the record this way.
- **Refused** is a 400 in the client's protocol naming the field, before that backend is contacted: more
  than one choice, log probabilities, audio, server-side tools, MCP servers, documents and files, JSON mode
  without a schema, and any content block or message type the gateway does not recognise. A refusal is per
  target: when the rule allows fallback, a later target that needs no translation is still tried.

Two protocol gaps are bridged rather than refused. An Anthropic-style backend requires an output limit, so
an OpenAI-style request without one gets the backend's `default_max_tokens`. OpenAI-style tool messages
have no error flag, so an Anthropic-style `is_error` result travels as content starting `[tool error] `,
and that prefix is read back as the flag on the way in. An OpenAI-style backend may interleave the arguments
of parallel tool calls, while an Anthropic-style client needs each call as one block; the gateway streams one
call at a time and holds the others (up to a bounded buffer) until the open call's arguments are complete,
then sends them in order. Going over the buffer is an error. A backend error, whole or mid-stream, reaches the
client with its status and message in the client's protocol.

Images given by URL are refused toward backends with `where: own` or `rented` unless the backend's
`image_urls` is `allow` (the default only for `frontier`), because the backend would fetch any address a
client names, inside the network included. The refusal is a 400 naming the field; inline image data is
always allowed.

A backend's 401 or 403 is about the gateway's own credential: the client gets a 502 made by the gateway,
with no backend text, and the server log gets the status. Any other backend error reaches the client only if
its body has the backend kind's documented JSON error shape; otherwise the gateway makes an error with the
same status. Error responses are always JSON with `x-content-type-options: nosniff`. A stream that breaks or
goes quiet after it has started ends with an error event in the client's protocol and then a dropped
connection, so the client cannot mistake half an answer for a whole one; a backend event that is not JSON
counts as a break. A stream counts as a success for the backend's health only when it completes. A client
that stops reading is cut off after the stream-idle time (recorded as `client_stalled`) and its slot freed.

The client's key is never sent to a backend. A backend's credential is never sent to a client. Hop-by-hop
headers are dropped and only a short allow-list of headers is forwarded.

### Routing in Phase 1

[routing.md](routing.md) follows one request through every routing step in order, with each record field
and its vocabulary.

Evals do not exist yet, so Phase 1 routes by written policy:

- **Rules**, tried in order; the first match wins. A rule matches on any of: model name, the key's team, repo
  hint, task hint. It names an ordered list of targets and whether fallback is allowed. The model name may be
  a pattern in which `*` matches any run of characters, anchored to the whole name (`claude-*`, `gpt-*`, `*`).
  Patterns are checked at startup: `*` is the only special character and a pattern may not contain `/`. An
  exact name wins over a pattern only by coming first in the list.
- **A routing table**, optional: a JSON file of rows, each a repo and task kind with a target and its
  evidence in plain words. `songbird eval table` writes it (version 2); version 1, exact rows only, is still
  accepted. Version 2 adds wildcard rows, where `*` stands for any repo or any task: `(repo, *)` for a known
  repo when the task is not given, `(*, task)` pooled across repos, and `(*, *)`. `*` is refused as a repo or
  task name everywhere else. The lookup takes the first row it finds, in this order:
  1. the exact `(repo, task)`;
  2. with a task, when the repo is not given, not in the table, or has no row for that task: `(*, task)`;
  3. with no task and a known repo: `(repo, *)`;
  4. `(*, *)`;
  5. no row: the rule's own order.

  A repo is known when the table has a row of its own for it. Rules say what is allowed; the table chooses
  among it. The row found applies only if its target is one of the matched rule's targets: it then goes
  first, and the rule's other targets follow only if the rule allows fallback. A row naming a target outside
  the rule is ignored (the lookup does not go on to a broader row), and the reason says so. The reason names
  which kind of row answered in plain words, and the route record's `table_row` holds it as one of `exact`,
  `repo_any_task`, `any_repo_task` or `any_any`. The table applies when the client asked for `songbird` or
  the rule matched the model name by pattern (a tool that sends its own model name has not chosen a backend).
  A name matched exactly by a rule, and the direct form `<backend>/<model>`, are what the client named and are
  never swapped.
- **Repo and task are hints, not boundaries.** A client can send any `x-songbird-repo` and `x-songbird-task`.
  A rule meant as a boundary (this group may only reach these backends) should match on team, which comes
  from the key, or the keys involved should be repo-locked.
- **A default rule.** If nothing matches and there is no default, the request is refused.

Fallback moves to the next target only when the policy allows it, only for unavailability (cannot connect, no
first byte in time, or a 429 or 5xx from the backend), and only before anything has been sent to the client.
A 4xx or a refusal from a backend is returned as it is. A backend that keeps failing is rested for a cooling-off
period and traffic moves on.

When the last allowed target answers with a 429 or 5xx, that answer goes to the client as the backend sent it.
The gateway writes its own 502 or 504 only when no target answered at all. A redirect from a backend is
treated as a misconfiguration: it is refused and never followed, so a credential cannot travel to another host.

The reason is written for a person. Examples:

- `rule "payments-build": no local model has passed build tasks in payments-api; using the frontier model`
- `rule "default": local first by policy (no eval evidence yet)`
- `rule "default": local backend gave no first byte within 120s; fell back to the frontier model`

### API keys

Format `sb_<id>_<secret>`. Shown once at creation. Stored: id, SHA-256 of the secret, name, team, default
repo, created, expires, revoked, last used. Verified keys are cached in memory for a few seconds, so a
revocation takes effect within that window; the window is configurable and documented.
Unknown key ids are cached as unknown for the same window, so repeated made-up ids do not reach the
database. Failed authentication is throttled per remote address with a token bucket (configurable, on by
default): while an address has no failures left, every request from it gets a 429 with `retry-after`, a good
key included. Successful requests take nothing from the bucket. The address is the connection's own remote
address (an IPv6 address counts by its /64); `X-Forwarded-For` and similar headers are not trusted yet, so
behind a proxy every client shares the proxy's bucket. The throttle holds a bounded number of addresses.

In Phase 1 keys are managed only by the `songbird keys` command on the server itself. There is no admin API
until Phase 5 brings sign-on and roles.

### Storage

SQLite in the data directory, behind an interface. Migrations are embedded and applied at start. A new data
directory is created 0700 and the database 0600. If they already exist with looser modes, `songbird serve`
warns at startup and leaves them as they are.

### Configuration

One YAML file plus environment overrides. It never contains a secret, only the name of the environment
variable or file that holds one. Relative paths in it resolve against the file's own directory. `songbird config check` validates a file without starting anything.

The gateway listens on `127.0.0.1` unless told otherwise, and refuses a non-loopback address without TLS
unless the operator states that a TLS-terminating proxy sits in front.

### Limits and timeouts

| Limit | Default |
|---|---|
| Request body | 32 MB |
| Concurrent requests per key | 16 |
| Requests per minute per key | 600 |
| Connect to backend | 10 s |
| First byte from backend | 120 s |
| Silence in a stream | 60 s |
| Whole request | 30 min |

All are configurable. A client that disconnects cancels the backend request.

### The route record

One JSON line per request: time, request id, key id, team, protocol, endpoint, streaming, model asked for,
repo and where it came from (`repo_source`), task, where it came from and the classify rule (`task_source`,
`classify_rule`), conversation affinity and the random conversation id (`affinity`, `conversation`), rule,
the kind of routing-table row that chose the target (`table_row`), backend, backend kind,
where it runs, model, reason, what it fell back from, relay mode
(passthrough, translated or estimate), the names of adjusted fields, status, backend status, time to first
byte, total time, tokens in and out and cache-read and cache-write tokens when the backend reports them,
bytes in and out, and an error class.

`tokens_in` is always the total input tokens, cached ones included, whatever the backend style: an
OpenAI-style backend's prompt tokens as reported (they already include cached tokens), and an
Anthropic-style backend's input tokens plus its cache-read and cache-write tokens. `tokens_cache_read` and
`tokens_cache_write` are the parts of that total read from and written to the cache. What the client
receives is in its own protocol's convention and is not changed by this.

Nothing on the request path waits on disk without a bound. A key lookup waits at most 5 seconds (then 503);
"last used" is written in the background; a log line waits at most 2 seconds and is dropped after that.

A route record waits at most 2 seconds to be written. One that fails or does not finish in time is not lost:
it is kept, in order, in an in-memory backlog of at most 10,000 records or 16 MB, whichever comes first.
While the backlog is not empty, new records join its tail instead of going to the destination, and a
background retry writes the head every second, backing off to every five seconds, until the backlog is
empty. Records that do not fit are dropped and counted. On shutdown the gateway makes one last attempt, of at
most 5 seconds, to write the backlog, and logs what was lost. A crash while the backlog is not empty loses
it. What else happens while the backlog is not empty is a setting, `log.on_record_failure`: `refuse` (the
default) answers new requests 503 in the client's protocol and makes `/readyz` report not ready, while
requests already streaming finish; `continue` serves requests as usual. The failure is logged once (then at
most once a minute while it lasts), and the recovery once, with how many records were written late and how
many were lost. Recovery needs no restart and no traffic: the retry is the probe.

Never recorded: prompts, completions, tool arguments, key secrets, backend credentials. Field names, block
types, tool names and ids chosen by a client or backend are not recorded either: reasons use fixed wording, and
a refusal sent back to the client may name its own field while the record's reason does not. The model name
asked for, the repo hint and the path of an unknown endpoint are recorded, clipped. Every string in a record
is clipped once more on the way out. Health checks are not
recorded either, so probes do not flood the log.

### Usage and cost report

`songbird report` reads the route record, nothing else, and says what happened and what it cost. Input is
`log.route_record` from `--config`, or one or more `--file` (`-` is standard input). It reads as a stream:
memory holds totals, fixed-bucket histograms and at most 1,000 groups per section (more are summed as
`(other)`), whatever the size of the input. A line that is not a route record (or is over 1 MB) is counted
and its position shown; it never stops the report. Filters: `--since` and `--until` (a duration back from
now such as `7d`, or a time), `--team`, `--repo`. `--format text|json`.

Sections: the period and request count; requests, share, errors and tokens (input, of which cached, cache
writes, output) by `where`, team, repo, task (with how the task was known) and backend/model; errors by
class; time to first byte and total time, median and 95th percentile, per `where`; routing table rows and
rules that answered, conversations started, kept and moved, and requests that fell back.

Percentiles come from log-spaced buckets 4% wide, reported at each bucket's geometric middle: within ±2% of
the true value. Cost is spend per backend and model at `backends[].prices` (own backends cost 0 unless
priced), set against one reference model: `--reference backend/model`, by default the frontier model with
the highest output price. The reference figure prices the *same token counts* at the reference's prices.
It is an estimate, because models count tokens differently, and the report says so. Cached input tokens are
priced at the full input price, so savings from caching are not counted for either side. A request whose
backend and model have no price is listed as unpriced and left out of every total, never counted as 0.

### Audit log

Every admin action leaves one JSON line in `log.audit` (default `audit.jsonl` in the data directory, mode
0600): keys created and revoked; machines invited, joined, approved and revoked; models added; the server
starting (with a SHA-256 of the effective config, never its contents) and stopping; the routing table
loaded at start (with the file's SHA-256). `model.removed` is in the vocabulary for when a remove command
exists; there is none yet. The table is read only at start, so "reloaded" is a server start.

Each entry has a sequence number, a UTC time, an actor (`os_user` and the operating-system user for
command-line actions; `system` for the server; the kind leaves room for a signed-in identity later), an
action from a fixed list, a target as kinds, ids, names and hashes only (never a key, an invite token or
any other secret), the previous entry's hash, and its own hash: SHA-256 over the entry's canonical JSON
without the hash. The first entry's `prev` is 64 zeros. Lines are appended under an exclusive file lock,
because the server and command-line commands write from different processes; the lock is held across the
action itself, so the order of entries is the order of actions.

If the entry cannot be written, the action does not happen: the log is checked (it opens for append and
its last line is whole) before acting, and an action that fails writes nothing. If the append fails after
the action, the command fails and says why; a key created in that window is revoked at once and never
shown, and an invite whose token is never shown cannot be used. A server whose audit log cannot be written
does not start, and a machine cannot join a coordinator that cannot audit the join.

`songbird audit verify` walks the chain and prints the head (sequence and hash) or the first line that
breaks it: an edited line (its hash no longer matches), a removed, added or moved line (`prev` does not
match), or a sequence gap. `songbird audit list` prints entries, filtered by `--since` and `--action`.

This is tamper-evident, not tamper-proof. Anyone who can rewrite the whole file can rewrite the whole chain,
and cutting lines off the end leaves a valid shorter chain. That is why the server logs the head hash
(`audit log head`, with sequence and hash) at start and every hour: once the server log is shipped
somewhere else, those lines are anchors that a rewritten or shortened audit log no longer matches.

## Compute pool (Phase 2)

The pool turns a company's laptops, workstations and GPU servers into one backend. One binary, two roles: the
**coordinator** runs inside `songbird serve` when `pool.enabled` is set; the **agent** is `songbird agent run`
on each machine. Code: `internal/pool/{wire,pki,coord,agent,standin}`.

### Trust and enrolment

- The coordinator owns a private certificate authority (ECDSA P-256, made on first start, key file 0600 in
  `data_dir/pool`). Its agent-facing listener, `pool.listen`, is separate from the gateway's and always speaks
  TLS 1.3 with a certificate from that authority. Agents never use the public trust store for it.
- `songbird machines invite [--name N] [--approve] [--ttl 1h]` prints a join command: the coordinator address
  (`pool.advertise`), a one-time token (stored as a SHA-256, single use, expiring) and the authority's pin.
- `songbird agent join` checks the coordinator's chain against the pin before sending anything, makes its key
  locally (it never leaves the machine) and sends the token with a signing request. It gets a client
  certificate valid `pool.cert_ttl` (24 h) that names the machine id the coordinator chose, and renews at
  half-life over mutual TLS with a fresh key. Its files are 0600.
- A machine is pending until `songbird machines approve <id>`, unless its invite was pre-approved. Pending
  machines may send heartbeats but get no work and no tunnels.
- `songbird machines revoke <id>`: every handshake is checked against the registry, and a running coordinator
  closes that machine's connections, open streams included, within a second.
  The agent, refused at its next handshake, stops its engines at once, logs why (revoked, or certificate
  expired) and how to re-enrol, and exits non-zero. A coordinator that is merely unreachable is different:
  the agent keeps its models for `--unreachable-grace` (2 min), then unloads them and keeps trying with backoff.

What this protects against: a stolen or replayed invite (single use, short-lived), a fake coordinator (pin), a
lost or retired machine (revocation, 24 h certificates), a machine claiming another's identity (the id is in
the certificate the coordinator signed). What it does not: an approved machine that answers dishonestly, or a
compromised coordinator host.

### Reaching a machine without inbound ports

The agent dials out and opens several tunnels: an HTTP request the coordinator upgrades (`101`) and hijacks,
after which the roles flip and the agent serves HTTP on that connection. To use a machine the coordinator
takes one of its idle tunnels and writes an ordinary request down it; streamed answers come back as they are
made. One request per tunnel at a time; the agent keeps four idle and opens more as they are taken, up to a
cap. The coordinator checks every idle tunnel every `pool.tunnel_keepalive` (5 s) with a ping the agent
answers itself, so a tunnel that died silently is dropped and replaced without a request finding it.

On the agent, the only things reachable through a tunnel are that ping and a reverse proxy to the local
engine for `POST /v1/chat/completions`, `/v1/completions` and `/v1/embeddings`. Only content type, accept and
length headers reach the engine. A heartbeat every `pool.heartbeat_interval` carries status up and the
desired models down; no heartbeat for `pool.machine_timeout` marks the machine offline.

### Engine and models

The agent runs llama.cpp's `llama-server` (on PATH or `--engine`), one process per loaded model, on loopback,
health-checked, restarted with backoff, stopped when unloaded. Each engine runs in its own process group with
a guard beside it (the same binary in a hidden mode) holding a pipe from the agent; if the agent dies, even by
SIGKILL, the pipe closes and the guard stops the engine's group, and the agent's next start reaps any leftover; its output goes to a size-capped log file on
the machine, never to the coordinator. `songbird models add <file> --name X` registers a file by size and
SHA-256 and links it (never copies it) into the coordinator's store. Agents fetch over mutual TLS with resume
and check the hash before use; fetched files are kept within `--cache-budget`, least recently used evicted
first. `--seed-dir` points at pre-seeded files (air-gapped installs), used only when their hash matches.

### Status and courtesy

The heartbeat reports CPU, memory, accelerator where detectable, OS, free memory, loaded models and their
state, requests in flight, and on macOS input idle time and battery. Everything a machine reports is
untrusted: text is cut to a fixed character set and length on arrival, names and hashes must match fixed
patterns, and nothing a machine chose reaches the route record or a response header.

A `server` always serves. A `laptop` serves only when its person has been away `--idle-after` (5 min) and it
is on mains; idle time it cannot read counts as busy. When the person returns it refuses new requests (the
coordinator tries another machine), lets in-flight ones finish for up to `--drain-limit`, then unloads.

### Placement and routing

Each registered model has `min_replicas` to `max_replicas` and a `context` in tokens per request (default
8192) in `pool.models`. The agent starts the engine with that context times its slot count, so every request
gets the same context whatever the slots, and reports it per model. Placement needs memory for the file ×
`pool.safety_factor` (weights and working buffers) plus the key/value cache: bytes per token, read from the
model file's header (2 × layers × key/value heads × head width × 2 bytes), × context × slots. A context beyond
what the model was trained for is cut to it. A prompt too long for the context is the request's fault: the
engine's 400 becomes a "prompt too long for this model as served" error in the client's protocol, and the
machine stays in service. Models go on approved, eligible machines with that memory free. A machine that leaves or stops being eligible loses its
models, which are placed again. When requests wait longer than `pool.scale_up_wait`, one more replica goes on
an idle machine; after `pool.scale_down_after` without such waits, one replica above the minimum is removed
from a machine with nothing in flight, laptops first.

A request goes to the ready machine with the fewest in flight (ties to the least recently used). When all are
at their slot limit it waits up to `pool.queue_wait`. A machine that gives no answer header within
`pool.answer_timeout`, breaks a connection or fails a keep-alive check is rested for `pool.cooldown`. A
failure before the answer header is retried once on another machine; nothing has reached the client then.
No ready machine is "unavailable", and the gateway's own fallback rule decides.

### Gateway integration

Backend kind `pool` speaks the OpenAI style. It is the same backend client as every other kind with the
coordinator as its transport, so routing, translation, error handling, stream accounting and fallback are the
gateway's own. The route record's `machine` field holds the coordinator-issued id of the machine that answered.

Not done yet: the evals choosing what the pool keeps loaded, and running evals on idle machines.

## Evals and evidence-based routing (Phases 3 and 4, planned)

Agents read each repo, build tasks that can be checked automatically against that repo's own code and tests,
and score every reachable model on them in sealed containers. The router then sends each kind of task in each
repo to the cheapest model that passed, counting speed as well as correctness, and to the frontier model
otherwise. `prototype/` shows the idea end to end on one laptop, with its limits written down.
