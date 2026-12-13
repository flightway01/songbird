# Client-library conformance tests

Proves an endpoint works with the two official client libraries that coding
tools use: `openai` (Chat Completions) and `@anthropic-ai/sdk` (Messages).
Every case goes through the SDK's own high-level calls and stream helpers,
never raw `fetch`. Versions are pinned exactly in `package.json`.

Cases, per SDK: non-streamed text, streamed text, tool call, tool round
trip, streamed tool call, system prompt + multi-turn history, image input
(accepted, or rejected with a typed 4xx SDK error), unknown model -> typed
NotFound/BadRequest error, wrong key -> typed AuthenticationError (optional),
stream abort via AbortController, 20 concurrent streams, and Songbird
response headers (optional). The model's wording is never asserted. Cases
where a model can legitimately fail to call a tool (3, 4, 5) are tried up
to 3 times, and the summary says how many attempts they needed.

## Run

Needs Node 20 or later (developed on Node 26). `npm ci` once, then `npm test`.
The output is the normal `node --test` report followed by a summary table.

Against a model server that speaks both styles (for example Ollama):

```sh
CONFORMANCE_OPENAI_BASE_URL=http://127.0.0.1:11434/v1 \
CONFORMANCE_ANTHROPIC_BASE_URL=http://127.0.0.1:11434 \
CONFORMANCE_API_KEY=anything \
CONFORMANCE_OPENAI_MODEL=llama3.2:3b \
CONFORMANCE_ANTHROPIC_MODEL=llama3.2:3b \
npm test
```

Against the gateway (substitute its address, a real key and the model names
its routing expects):

```sh
CONFORMANCE_OPENAI_BASE_URL=http://<gateway>/v1 \
CONFORMANCE_ANTHROPIC_BASE_URL=http://<gateway> \
CONFORMANCE_API_KEY=<gateway key> \
CONFORMANCE_OPENAI_MODEL=<model> \
CONFORMANCE_ANTHROPIC_MODEL=<model> \
CONFORMANCE_BAD_KEY_EXPECT_401=1 \
CONFORMANCE_EXPECT_HEADERS=1 \
npm test
```

## Variables

| Variable | Meaning |
|---|---|
| `CONFORMANCE_OPENAI_BASE_URL` | Base URL given to the `openai` client, including `/v1`. Required. |
| `CONFORMANCE_ANTHROPIC_BASE_URL` | Base URL given to the Anthropic client, without `/v1` (the SDK adds `/v1/messages`). Required. |
| `CONFORMANCE_API_KEY` | Key both clients send (`Authorization: Bearer` / `x-api-key`). Required. |
| `CONFORMANCE_OPENAI_MODEL` | Model name the `openai` client sends. Required. |
| `CONFORMANCE_ANTHROPIC_MODEL` | Model name the Anthropic client sends. Required. |
| `CONFORMANCE_BAD_KEY_EXPECT_401` | `1` enables case 8b: a wrong key must give the SDK's `AuthenticationError`. Leave unset for servers that accept any key. |
| `CONFORMANCE_EXPECT_HEADERS` | `1` enables case H: `x-songbird-request-id`, `-backend`, `-model`, `-rule` and `-reason` must be present on non-streamed and streamed responses, read through each SDK's `.withResponse()`. |
| `CONFORMANCE_TIMEOUT_MS` | Per-request client timeout. Optional, default 60000. |

The clients run with `maxRetries: 0`, so the SDKs do not retry away a
protocol error. A wrong or unreachable base URL fails every case within the
timeout and does not hang.
