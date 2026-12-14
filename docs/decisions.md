# Decisions

One entry per decision that would be expensive to reverse or easy to forget. Newest last. Change a decision by
adding an entry that replaces it, not by editing history.

## 1. Songbird has its own compute pool (12 Dec 2026)

The pool that turns a company's machines into one endpoint is written for this product and owned outright,
because the product is sold to other companies. Mesh LLM (Apache 2.0) was studied as a reference for how such
a pool behaves. No code is copied from it.

**Ideas kept:** a whole model on one machine; a short-lived, revocable certificate per machine; a machine that
times out is rested and traffic moves on; a person's own work outranks pooled requests on their machine; a
busy model is loaded onto idle machines as demand rises.

**Left out:** public networks of strangers, payments and receipts, peer-to-peer discovery, and splitting one
model across machines.

## 2. Self-hosted in the customer's network

The customer runs Songbird. Their code and prompts do not pass through any service of ours.

## 3. Go for the server side, TypeScript for the console and the site

Go gives each machine one small program with nothing else to install. This replaces the prototype's
"TypeScript throughout".

## 4. One binary, one subcommand per role

`songbird serve`, `songbird agent`, `songbird keys` and so on. One artefact to build, sign, ship and support.
Roles stay separate packages inside it so they can be split later if a customer's scale needs it.

## 5. llama.cpp runs the models

It is open source under a permissive licence. Everything around it is ours. Writing an engine would be a large
project with no advantage a buyer would notice.

## 6. Machines connect outward to one coordinator

No inbound ports on laptops and no peer-to-peer mesh. Office firewalls and home Wi-Fi are then not a problem,
and there is one place to enrol, revoke and audit.

## 7. The gateway speaks plain HTTP to its backends

The gateway relays requests and streams without re-typing them, so fields it does not know about (new
parameters, beta features, reasoning blocks) pass through untouched. A typed client library would drop them.
Vendors' official client libraries are used the other way round, as test clients that prove the gateway is
compatible.

## 8. SQLite first, behind an interface

One file, no extra service to install, pure-Go driver. Storage sits behind an interface so a shared database
can replace it in Phase 5 when a customer needs more than one gateway.

## 9. API keys are random, shown once, stored hashed

Format `sb_<id>_<secret>`. The id is public and appears in logs. Only a SHA-256 of the secret is stored; the
secret has 256 bits of randomness, so a slow password hash adds nothing. Comparison is constant-time.

## 10. No prompt or completion is stored or logged by default

The route record holds who, where, which model, why, how long and how many tokens. Never the content.

## 11. No silent model switching

Every response names the backend and model that answered and the reason. A fallback happens only where the
policy allows it and only before the first byte has reached the client, and the reason then says so. For the
same reason, a vendor's own automatic fallback to another model is never switched on by the gateway; a client
that asks for it in its own request is passed through unchanged.

## 12. Route per task, not per message

Changing model in the middle of a conversation throws away cached context and the model's reasoning state. A
routing decision is meant to hold for a conversation unless the policy escalates it.

## 13. The frontier model is configuration

Its vendor and model name live in the customer's config, never in code or prose. Documents say "frontier
model".

## 14. Module path and hosting

`github.com/flightway01/songbird`. Local git first; nothing is pushed until the owner says so, and the
repository is private when it is.

## 15. Third-party modules

Standard library first. Each module added to the product (not to tests or dev tools) is listed here with its
reason.

| Module | Used for | Why not the standard library |
|---|---|---|
| `go.yaml.in/yaml/v3` | Reading the config file strictly (unknown keys, duplicate keys and wrong types are errors, with line numbers) | The standard library has no YAML. This is the maintained continuation of `gopkg.in/yaml.v3` under the YAML organisation. |
| `modernc.org/sqlite` | The SQLite store (decision 8) | The standard library has no database driver. Pure Go, so the binary still builds with `CGO_ENABLED=0`. Brings its own runtime modules (`modernc.org/libc` and others) as indirect dependencies. |

## 16. The machine pool is removed (14 Dec 2026)

The founder decided to remove the machine pool: the coordinator, the machine agents, `kind: pool` and the
`agent`, `machines` and `models` commands. Routing targets are open-weight models, hosted for the company
(`where: hosted`, by a provider or on compute it rents) or on the company's own hardware (`where: own`), plus
a frontier model (`where: frontier`). All of them are ordinary backends reached over an OpenAI-style or
Anthropic-style endpoint. Local hardware is optional.

An earlier review judged the pool the least differentiated part of the product, and a company that wants
models on its own hardware can still run them behind an ordinary model server.

This replaces decisions 1, 5 and 6, and `songbird agent` in decision 4 no longer exists. The `where` value
`rented` is renamed `hosted`. A config that still has `pool:` or `kind: pool` fails `songbird config check`
with a message saying what to use instead; a data directory and an audit log from the earlier version still
open and verify.
