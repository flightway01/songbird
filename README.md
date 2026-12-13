# Songbird

Songbird is a self-hosted product that a company installs inside its own network.
It gives the company's AI coding tools one endpoint, tests models on the company's own code,
and routes each request to a model on the company's own pooled machines or to a frontier model,
recording a reason for every route.

**Status:** pre-release. The foundation is in place; the gateway is being built. See the [roadmap](docs/roadmap.md).

## Layout

| Path | What it holds |
| --- | --- |
| `cmd/songbird/` | The single `songbird` binary; every role is a subcommand |
| `internal/cli/` | Command dispatcher and the command table |
| `internal/version/` | Build information stamped at link time |
| `docs/` | Architecture, roadmap and decision records |
| `prototype/` | The first single-laptop version and its real run (reference only; tested by `make check`) |
| `site/` | The public one-page site |
| `tools/` | Generator for the site's drawing |
| `.github/workflows/` | CI: `make check` and `make vuln` |

## Build and test

Requires Go (version in `go.mod`) and, for the prototype tests, Node.
Dev tools (staticcheck, gitleaks, govulncheck) are pinned in the `Makefile`
and run with `go run`, so nothing is installed globally.

```sh
make check   # format, vet, lint, test, build, secret scan, prototype tests
make help    # list all targets
```

## Documentation

- [Architecture](docs/architecture.md)
- [Roadmap](docs/roadmap.md)
- [Decisions](docs/decisions.md)

Proprietary. Not open source.
