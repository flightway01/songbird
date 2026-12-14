# Songbird

A router that knows your context. Site: [songbird.cx](https://songbird.cx)

Songbird is a self-hosted product that a company installs inside its own network.
It gives the company's AI coding tools one endpoint, tests models on the company's own code,
and routes each request to an open-weight model or to a frontier model, recording a reason for every route.
An open-weight model can be hosted for the company, by a provider or on compute it rents, or run on the
company's own hardware behind an ordinary model server; own hardware is optional.

**Status: pre-release. Not ready to deploy.** There are no customers and no pilot yet.
Everything below has been run on one laptop only, and every "frontier" result so far used a stand-in
(a second local model), because no frontier key was available. A hosted open-weight backend is the same
code path as any OpenAI-style backend, and has been exercised only against a local model server and
stand-ins, not against a real hosting provider. The [roadmap](docs/roadmap.md) lists, phase by phase, what
has been shown to work and what has not.

## What is here

| Part | What it does today |
| --- | --- |
| **Gateway** (`songbird serve`) | One endpoint that speaks both common API styles, with API keys, limits, streaming, translation between the two styles, routing rules, fallback, and one record line per request that never holds prompt or answer text |
| **Evals from your code** (`songbird eval`) | Builds tasks from a repository and keeps only those its own tests can grade; scores models on them, with the code in the prompt or with tools to find it; writes the routing table the gateway loads |
| **Routing on evidence** | The gateway works out the repo and the kind of task for an unchanged coding tool, looks the pair up in the table, and keeps a conversation on one model |
| **Controls** (`songbird report`, `audit`) | A usage and cost report from the route record, and a hash-chained log of admin actions with a verify command |

One finding worth knowing before reading further: on the laptop used for these runs, no local model
currently earns any kind of work. With tool-use tasks, the routing table sends everything to the
frontier target. The evals caught that; an earlier, easier set of tasks had not.

## Build and test

Requires Go (version in `go.mod`) and, for the prototype tests, Node.
Dev tools (staticcheck, gitleaks, govulncheck) are pinned in the `Makefile`
and run with `go run`, so nothing is installed globally.

```sh
make check   # format, vet, lint, test, build, secret scan, prototype tests
make help    # list all targets
```

Then:

```sh
./bin/songbird help
./bin/songbird config check --config songbird.example.yaml
```

`songbird.example.yaml` and `songbird-evals.example.yaml` document every setting.

## Layout

| Path | What it holds |
| --- | --- |
| `cmd/songbird/` | The single `songbird` binary; every role is a subcommand |
| `internal/gateway/`, `backend/`, `translate/`, `routing/`, `hints/` | The gateway: relay, the two API styles, rules, the routing table, repo and task detection |
| `internal/keys/`, `store/`, `record/`, `audit/`, `report/` | API keys, the database, the route record, the audit log, the usage report |
| `internal/evals/` | The evals engine: tasks, sandboxed grading, scores, the table, the held-back comparison |
| `docs/` | Architecture, routing, evals, roadmap, decision records, raw output of sample runs |
| `test/` | Client-library conformance tests run through the gateway |
| `prototype/` | The first single-laptop version and its real run (reference only; tested by `make check`) |
| `site/`, `tools/` | The public one-page site and the generator for its drawing |
| `.github/workflows/` | CI: `make check` and `make vuln` |

## Documentation

- [Roadmap](docs/roadmap.md): phases, what has been shown, what the runs taught
- [Architecture](docs/architecture.md)
- [Routing](docs/routing.md)
- [Evals](docs/evals.md)
- [Decisions](docs/decisions.md)

## Licence

Copyright (c) 2026 FlightWay. All rights reserved. The source is public to read.
No licence to use, copy, modify or distribute it is granted; see [LICENSE](LICENSE).
