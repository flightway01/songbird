# Roadmap

Songbird is built in phases. A phase is done only when its "done when" line has been shown to hold, not when
its code exists. Update the Status column as phases land.

| # | Builds | Done when | Status |
|---|---|---|---|
| 0 | **Foundation:** one repository, tests, automatic checks, no secrets | A fresh copy builds and passes tests with one command | Done (12 Dec 2026) |
| 1 | **Gateway:** endpoint, API keys, a logged reason per route | Existing coding tools work through it unchanged, under load | In progress |
| 2 | **Compute pool:** agent, coordinator, enrolment, model delivery, health | Several machines answer as one endpoint; unplugging one loses no other request; a laptop in use is left alone | In progress |
| 3 | **Evals from real code**, run on the pool when idle | A repeatable eval on three real repos where a strong model clearly beats a weak one | In progress: engine merged (13 Dec 2026), first real runs under way |
| 4 | **Routing and placement on evidence** | On held-back tasks, routed traffic matches frontier-only quality at a measured lower cost | Not started |
| 5 | **Company controls:** single sign-on, roles, budgets, audit log, rules for which machines may see which repos | A security reviewer's checklist passes | Not started |
| 6 | **Made to sell:** admin console, signed installers, rollout through device-management tools, licence keys, offline install, docs | An outsider installs it from the docs alone | Not started |
| 7 | **Pilot** | The pilot team keeps using it | Not started |

Phases 2 and 3 were planned to start once 1 was done. They were started early, on 13 Dec 2026,
alongside the gateway's last slice, each in its own working copy; they are merged only after the
gateway work they touch has landed.

## Phase 1 in slices

| Slice | Contents | Status |
|---|---|---|
| 1a | Config, storage, API keys, the server shell, limits, health, the route record | Done |
| 1b | Backends, same-protocol relay with streaming, routing policy, fallback, reasons | Done |
| 1c | Translation between the two inbound protocols, both directions, with streaming and tool calls | Done |
| 1d | Proof: official client libraries and a real coding tool through the gateway, a load test, a security review | In progress. Done: both client libraries pass in all four client-and-backend combinations; a real coding tool completes a tool loop through the gateway; an independent security review found seven problems and all are fixed and re-tested. Left: load numbers |

## What the prototype already showed

`prototype/` is the first, single-laptop version of the idea. Its real run is in
`prototype/sample-run/README.md`. Four findings carry into the phases above:

- **A fallback must never pick a model that passed nothing.** (Phase 4)
- **Speed is a routing input.** A correct answer in 90 seconds is not the same as one in 2. (Phases 3 and 4)
- **Four tasks per cell is too few.** One answer moves a score by 25 points. (Phase 3)
- **Keyword matching misreads requests.** Which repo and which kind of task must come from stronger signals. (Phase 4)

## Outside the code

These are company processes. The code prepares for them and cannot deliver them: an outside security test,
SOC 2, support cover, and code-signing certificates for the installers.

## Needed along the way

- **Hardware for pool testing (Phase 2):** at least two machines, one with a real GPU if possible.
- **A frontier-model key or sign-in (Phases 1 and 4):** until one is available, the frontier leg is tested
  against a stand-in only, and every document that mentions it must say so.
- **Docker (Phase 3):** for sealed eval containers.
