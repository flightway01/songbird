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
| `docs/` | This file, the roadmap, decisions |
| `prototype/` | The first single-laptop version and its real run. Reference only. |
| `site/` | The public one-page site |

## Gateway (Phase 1)

### Request path

1. **Accept.** Enforce body size and header timeouts. Assign a request id.
2. **Authenticate.** An API key in `Authorization: Bearer` or `x-api-key`. Everything except the two health endpoints needs one.
3. **Read the request.** Which protocol, which model name was asked for, streaming or not, and two optional
   hints: `x-songbird-repo` and `x-songbird-task` (`build`, `verify` or `research`). A key can carry a default repo.
4. **Decide.** The router returns a decision: an ordered list of targets (backend + model), the rule that
   matched, and a reason in plain words.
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
| `<backend>/<model>` | Address a backend directly, if the policy allows it for this key |
| anything else | Matched against route rules; no match is an error, not a guess |

### Response headers

`x-songbird-request-id`, `x-songbird-backend`, `x-songbird-model`, `x-songbird-rule`, `x-songbird-reason`.
They are set before the first byte of the body, streamed or not.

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
config; nothing in a client request can name a URL.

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
  reasoning text in an answer (no reasoning block is invented). Parts dropped from an answer after a stream
  has started can no longer go in a header; they are in the route record.
- **Refused** is a 400 in the client's protocol naming the field, before that backend is contacted: more
  than one choice, log probabilities, audio, server-side tools, MCP servers, documents and files, JSON mode
  without a schema, and any content block or message type the gateway does not recognise. A refusal is per
  target: when the rule allows fallback, a later target that needs no translation is still tried.

Two protocol gaps are bridged rather than refused. An Anthropic-style backend requires an output limit, so
an OpenAI-style request without one gets the backend's `default_max_tokens`. OpenAI-style tool messages
have no error flag, so an Anthropic-style `is_error` result travels as content starting `[tool error] `,
and that prefix is read back as the flag on the way in. A backend error, whole or mid-stream, reaches the
client with its status and message in the client's protocol.

The client's key is never sent to a backend. A backend's credential is never sent to a client. Hop-by-hop
headers are dropped and only a short allow-list of headers is forwarded.

### Routing in Phase 1

Evals do not exist yet, so Phase 1 routes by written policy:

- **Rules**, tried in order. A rule matches on any of: model name, key or team, repo hint, task hint. It names
  an ordered list of targets and whether fallback is allowed.
- **A routing table**, optional: a file mapping repo and task kind to a target with its evidence. Phase 3
  produces it. Until then the prototype's table can be converted and loaded, which is enough to demonstrate
  routing on real scores. The table applies only when the client asked for `songbird`; a model the client
  named itself is never swapped.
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

In Phase 1 keys are managed only by the `songbird keys` command on the server itself. There is no admin API
until Phase 5 brings sign-on and roles.

### Storage

SQLite in the data directory, behind an interface. Migrations are embedded and applied at start.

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
repo, task, rule, backend, backend kind, where it runs, model, reason, what it fell back from, relay mode
(passthrough, translated or estimate), the names of adjusted fields, status, backend status, time to first
byte, total time, tokens in and out and cache-read and cache-write tokens when the backend reports them,
bytes in and out, and an error class.

Never recorded: prompts, completions, tool arguments, key secrets, backend credentials. Health checks are not
recorded either, so probes do not flood the log.

## Compute pool (Phase 2, planned)

- **Agent:** a small program on each laptop, workstation or GPU server. It reports the hardware, fetches models
  from the company's own store and serves whole models through llama.cpp. It dials out to the coordinator and
  holds that connection open; requests reach it over that connection.
- **Coordinator:** enrols machines an admin approves, issues each a short-lived certificate that can be
  revoked, tracks health, rests machines that time out, and decides which machine loads which model.
- **Courtesy:** a person's own work outranks pooled requests on their machine.

The part made for this product: the evals drive the pool. They decide which models it keeps loaded, and they
run on it when machines are idle.

## Evals and evidence-based routing (Phases 3 and 4, planned)

Agents read each repo, build tasks that can be checked automatically against that repo's own code and tests,
and score every reachable model on them in sealed containers. The router then sends each kind of task in each
repo to the cheapest model that passed, counting speed as well as correctness, and to the frontier model
otherwise. `prototype/` shows the idea end to end on one laptop, with its limits written down.
