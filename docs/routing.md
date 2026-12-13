# How a request is routed

This page follows one request to a model endpoint (`/v1/chat/completions`, `/v1/messages`,
`/v1/messages/count_tokens`) through the gateway, in the order the gateway works, and lists every route
record field that comes from routing with its vocabulary. The configuration lives in `songbird.yaml`; the
example config (`songbird.example.yaml`) comments every setting named here.

## 1. Key

The API key (`Authorization: Bearer` or `x-api-key`) gives the key id, the team, and optionally a default repo,
which may be locked (`songbird keys create --repo R --repo-locked`). The team comes only from the key, so a
rule meant as a boundary matches on team. Record: `key_id`, `team`.

## 2. Repo

The first that applies:

1. **The key is repo-locked:** its own repo, always. An `x-songbird-repo` header naming another repo is refused
   with 403 (`error_class: repo_locked`); a header naming the key's own repo is fine.
2. **The `x-songbird-repo` header**, as sent.
3. **Detection**, when `repos:` is configured. The gateway reads the system prompt (a top-level `system`, or
   `system` and `developer` messages before the first user message) and the first user message, at most
   64 KiB of each. A configured repo matches when one of its `paths` appears as whole consecutive folder names
   of an absolute path in that text (`payments-api` matches `/home/dev/payments-api/src`, not
   `/home/dev/payments-api-old`; `work/web` needs both folders, in that order), or one of its `remotes` appears
   (case ignored; `:` is read as `/`, so `github.com/acme/web` also matches `git@github.com:acme/web.git`).
   At most 256 absolute paths are examined in each text. Exactly one repo matching is the answer; several is no
   answer.
4. **The key's default repo.**

Record: `repo` (a configured or key-given name) and `repo_source`:

| `repo_source` | meaning |
|---|---|
| `key_lock` | the key is locked to `repo` |
| `header` | `x-songbird-repo` |
| `detected` | exactly one configured repo matched |
| `key_default` | nothing else applied; the key's default |
| `ambiguous` | several configured repos matched; the key's default, if any, was used |
| `none` | no repo |

## 3. Task kind

The first that applies:

1. **The `x-songbird-task` header**: `build`, `verify` or `research` (anything else is a 400).
2. **`classify.rules`**, in order; the first rule whose every condition holds gives its task. Conditions:
   `model` (an exact name or anchored `*` pattern on the model asked for), `tools_any`, `tools_all`,
   `tools_none` (exact tool names offered), `has_tools` (`true` or `false`), `system_contains` (any of these
   substrings of the system prompt as read above), `user_agent` (an exact value or `*` pattern).
3. **Unknown.**

Unknown is deliberate. The gateway does not guess a task from the words of a prompt: a wrong guess would send
a build to a model that has only passed research, and no one could see why. An unknown task gets the
routing table's `(repo, *)` row, which only a model that passed every kind of task earns. The example config
ships one starting rule: a request offering tools, none of which can change files or run commands, is
`research`.

What the research evidence means: a `research` row says how a model did on questions about this repo's code
(which function calls which, which type implements an interface), graded by the letter it chose. In
**loop** mode, the table's default since the evals' fourth round, the code is not in the prompt: the model
had to find and read it with `list_files`, `read_file` and `search`, which is what a coding tool's
read-only loop asks of it. In **oneshot** mode the code was in the prompt, so passing says only that the
model can read code it is shown, not that it can find it with tools. The evidence line names the mode, and
a table decided on one-shot results should not be trusted for tool-using traffic.

Record: `task`, `task_source` (`header`, `rule` or `none`), and `classify_rule` (the configured name of the
rule that matched).

## 4. Rule

`routing.rules`, in order; the first whose `match` holds (model name or pattern, team, repo, task) gives the
allowed targets, whether to fall back, and a reason. `<backend>/<model>` addresses a backend directly when
`routing.allow_direct` is on (rule `direct`). No match is a 404 (`error_class: no_route`). Record: `rule`.

## 5. Table row

When the client asked for `songbird`, or the rule matched the model by pattern, the routing table may put
one of the rule's targets first (see the architecture doc, "Routing in Phase 1", for the lookup order).
Record: `table_row`: `exact`, `repo_any_task`, `any_repo_task` or `any_any`; absent when no row applied.
`table_row` says what the table answered; with affinity `kept` (below) the conversation's own target may go
first instead, and the reason says so.

## 6. Conversation

Switching models in the middle of a conversation throws away the backend's prompt cache, and reasoning
blocks do not carry across models. So the first routed request of a conversation decides, and the later ones
follow it (`routing.affinity`, on by default).

- **Which conversation.** A hash, kept in memory only, of the key id, a session hint, the system prompt and
  the sorted tool names. The session hint is the first present of: a header listed in
  `routing.affinity.session_headers` (default `x-claude-code-session-id`, `x-session-id`), the body's
  `metadata.user_id`, `prompt_cache_key` or `user`; with none of these, the first user message.
- **Seen before:** the stored target goes first if the matched rule still lists it and its backend is not
  resting (`kept`); otherwise the decision stands and the conversation moves to whatever answers (`moved`).
  **First sight:** `new`. A fallback to another target before the first byte moves the conversation too
  (`moved`), and later requests follow the new target. Affinity wins over a hint that changes later in the
  same conversation: a conversation started with no task stays where it started when a later request says
  `build`.
- **Not applied** to `<backend>/<model>` requests and token counts.
- Entries expire after `ttl` (default 30m) idle; past `max_conversations` (default 100,000) the least
  recently used are dropped. The map lives in one gateway process: several gateways behind a balancer each
  keep their own, and a restart forgets it.

Record: `affinity` (`new`, `kept` or `moved`) and `conversation`, a random id made when the conversation
was first seen and never derived from anything the client sent. Response header: `x-songbird-affinity`.

## 7. Fallback

With `fallback: unavailable`, a target that cannot be reached, gives no first byte in time, or answers 429 or
5xx before anything has been sent moves the request to the next allowed target; resting backends are tried
last. Record: `backend`, `backend_kind`, `where`, `model`, `fell_back_from`, `reason`.

## What is read, and what is kept

Everything read from the system prompt, the messages, the tool list and the session hint stays in memory for
the length of the request (and, as a hash, in the conversation map). None of it is logged, recorded or put in
a response header: the record gains only configured names (`repo`, `classify_rule`), fixed words
(`repo_source`, `task_source`, `affinity`) and the random `conversation` id. The reads are bounded: 64 KiB of
the system prompt and of the first user message, 256 absolute paths in each, 512 tool names, 4 KiB of a
session hint, and the first 64 messages walked looking for the first user message.

## Not attempted

- Guessing the task kind from the words of a prompt.
- Reading a repo from anything but absolute paths and remote URLs in the system prompt and first user
  message (no reading of file contents, tool results or later messages).
- Sharing conversations between gateway processes.
