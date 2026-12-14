# Roadmap

Songbird is built in phases. A phase is done only when its "done when" line has been shown to hold, not when
its code exists. Update the Status column as phases land.

| # | Builds | Done when | Status |
|---|---|---|---|
| 0 | **Foundation:** one repository, tests, automatic checks, no secrets | A fresh copy builds and passes tests with one command | Done (12 Dec 2026) |
| 1 | **Gateway:** endpoint, API keys, a logged reason per route | Existing coding tools work through it unchanged, under load | Shown with local and stand-in backends (13 Dec 2026); one check left: a real frontier service |
| 2 | **Compute pool:** agent, coordinator, enrolment, model delivery, health | Several machines answer as one endpoint; unplugging one loses no other request; a laptop in use is left alone | Removed (14 Dec 2026), see [decision 16](decisions.md). Before removal: merged (13 Dec 2026); the first two parts shown on one machine with several agent processes and with a real engine; never on separate machines, and the laptop behaviour covered by tests only |
| 3 | **Evals from real code** | A repeatable eval on three real repos where a strong model clearly beats a weak one | In progress: engine merged (13 Dec 2026), with one-shot tasks and tool-use tasks; run on two repos, both our own; a strong model has not been scored (no frontier key) |
| 4 | **Routing and placement on evidence** | On held-back tasks, routed traffic matches frontier-only quality at a measured lower cost | In progress. Done: a table written from real scores answers every request, with pooled evidence where it has no exact row; the gateway works out repo and task for an unchanged coding tool and keeps a conversation on one model; the held-back comparison runs; eval tasks exercise tool use, and the table decides on them by default. Left: that comparison against a real frontier model with real prices. (Placing models on pool machines from the same evidence was dropped with the pool.) |
| 5 | **Company controls:** single sign-on, roles, budgets, audit log, rules for which backends may see which repos | A security reviewer's checklist passes | In progress (13 Dec 2026). Done: a usage and savings report from the route record; a hash-chained audit log of admin actions with a verify command. Left: single sign-on, roles, budgets, rules for which backends may see which repos |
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
| 1d | Proof: official client libraries and a real coding tool through the gateway, a load test, a security review | In progress. Done: both client libraries pass in all four client-and-backend combinations; a real coding tool completes a tool loop through the gateway; an independent security review found seven problems and all are fixed and re-tested; 1,000 concurrent streamed requests complete against a stand-in backend; route records survive a stalled or failed disk (500 of 500 in a live test). Left: a call to a real frontier service (no key on the build machine yet) |

## What has been shown so far

All of this was run on one laptop on 13 Dec 2026. There is no frontier key on that machine, so the
"frontier" in these runs is a stand-in: a second local model behind the frontier backend. The machine pool
was removed on 14 Dec 2026 ([decision 16](decisions.md)); the results below marked *from the removed pool*
are kept as a record and no longer describe the product.

Routing targets are now open-weight models, hosted (`where: hosted`) or on the company's own hardware
(`where: own`, optional), plus a frontier model. A `hosted` backend is the same code path as any
OpenAI-style backend. It has been exercised only against a local model server and stand-ins, not against
a real hosting provider.

- **Coding tools through the gateway.** Both official client libraries pass 24 of 24 cases in pass-through
  and in translation. A real coding tool completed a tool loop through the gateway against a local model,
  routed by its own model name.
- **Tasks from real code.** From this repository the engine built and verified 122 Go tasks and 104 Node
  tasks. A task is kept only if the repo's own tests pass on the original code and fail when the code is
  removed or broken.
- **One model, different results by task.** A 3-billion-parameter local model, graded by those tests,
  with the code handed to it in the prompt (one-shot tasks):

  | Repo | Build | Verify | Research |
  |---|---|---|---|
  | Go code | 6 of 37 | 6 of 28 | 20 of 22 |
  | Node prototype | 1 of 23 | 3 of 17 | 24 of 27 |

  The research column is too kind to the model. See "Tool-use tasks, and a correction" below.

- **Routing on that evidence.** The table written from those scores sent research requests to the company's
  own machine and build and verify requests to the frontier stand-in, each with the evidence as its reason.
  A request with no repo or task, or for a repo the table has not seen, fell back to the written rule.
  (That table was written from the one-shot scores; on tool-use scores it no longer keeps research on
  the company's own machine.)
- **The pool as the own-machines target** *(from the removed pool)*. One agent served the same model file
  through a real engine; a research request was answered by that machine and the route record named it.
- **Several machines as one endpoint** *(from the removed pool)*. With three agent processes and a
  stand-in engine, 30 concurrent requests spread across all three; killing one machine cut off only the
  requests in flight on it.

- **The gateway under load.** Against a stand-in backend on the same laptop, 100, 500 and 1,000 streamed
  requests at once all completed, half of them translated between the two API styles. The gateway added a
  median of 1 to 2 ms to the first byte at 100 at once and 10 to 85 ms at 500 and 1,000 (two runs, which
  disagree: client, gateway and backend share the machine), and used 40 to 180 MB of memory.
- **A machine that is killed, revoked or sent too long a prompt** *(from the removed pool)*. With a real
  engine: killing the agent hard took its engine with it within 1.5 seconds; a revoked machine stopped
  its engine and exited within a second; a prompt too long for the model as served got a clear refusal in
  the client's own protocol and the machine kept serving.

- **An unchanged coding tool, routed by its context.** A real coding tool was run in a folder named after
  a repo the table knows, with no Songbird headers. The gateway found the repo from the working folder in
  the request. Offered only read-only tools, the request was classed as research and both turns of its
  tool loop went to the company's own machine; offered tools that can edit, its task stayed unknown and
  both turns went to the frontier stand-in. Each conversation kept one model and got its own random id.
  Nothing from the prompt, the file it read or its path reached the route record or the log.
- **The held-back comparison.** On the prototype's 37 held-back tasks, routed traffic passed 14 and the
  frontier stand-in alone passed 14; 13 of the 37 (the research tasks) were served by the company's own
  machine, in a median 1.5 seconds against 45. Raw output: [sample-runs/2026-12-13](sample-runs/2026-12-13/README.md).
  This comparison used one-shot tasks, so its research figures carry the flaw described next.
- **Tool-use tasks, and a correction.** The research figures above (20 of 22, 24 of 27, and 13 of 13 in
  the comparison) overstate the small model. On 22 of the prototype's 40 research questions, the file
  names shown beside the options gave the answer away, and every question handed the model the code in
  the prompt, which is not how a coding tool works. The engine now also builds tool-use tasks: the model
  gets tools (read-only for research; edit and run-the-tests for build and verify) and has to find the
  code itself, and the leaking file names are gone. On a fresh build of the prototype's tasks, the same
  small model scored:

  | Mode | Build | Verify | Research |
  |---|---|---|---|
  | Tool use | 0 of 22 | 0 of 19 | 10 of 21 |
  | One-shot, file names fixed | not re-run | not re-run | 22 of 22 |

  The table written from the tool-use scores sends all three kinds of work to the frontier target. On
  this laptop, no local model currently earns any kind of work. Two earlier tool-use runs on a
  different build of the research tasks scored 10 and 16 of 28: the result moves from run to run and
  stays under the bar.
- **A usage report and an audit log.** From 12 requests sent through a running gateway by two teams,
  `songbird report` listed where they went, per team, repo, task, backend and rule, with speed, errors
  and cost; against a priced stand-in for the frontier it put the same requests at 0.0015 all-frontier
  and 0.0009 as routed. Unpriced requests are listed and never counted as 0. Every admin action in that
  run (two keys made, one revoked, server start and stop) is one line in a hash-chained audit log.
  `songbird audit verify` passed on the untouched log and failed, naming the line, when one entry was
  edited and when one was removed. With the log made unwritable, creating a key was refused and no key
  was made. One limit: lines removed from the end leave a valid, shorter chain, so that is caught only
  by comparing against the head hash the server logs at start and every hour.

What these runs do not show: a real hosting provider, a real frontier model, real prices, or a third-party
repository (nor, while the pool existed, separate machines). The comparison above shows the measurement
working; with a stand-in for the frontier it does not meet the bar Phase 4 is judged by.

What the runs taught:

- **How a model is served changes its score** *(from the removed pool)*. Served by the pool with four
  request slots sharing a 4,096-token context, the same model failed 13 of 49 research tasks that it could
  answer when served with the full context, because those prompts no longer fitted. Evidence has to be measured through the path
  that will serve the traffic. Context then became a setting of each pool model (8,192 tokens per request by
  default); with it, the same tasks scored 20 of 22 and 24 of 27 through the pool, the same as when the
  model is served directly.
- **A cut-off answer is not a wrong answer.** A larger local model (9 billion parameters) scored 3 of 20
  build, 1 of 17 verify and 20 of 20 research on the Node prototype, at a median of 28 to 64 seconds a
  task. All 26 of its failures counted as "no code" had run out of output allowance before the model
  finished reasoning. Those scores measure how it was served, not what it can do; the engine should name
  cut-off answers separately, and that run should be repeated with a larger allowance.
- **Passing the research tasks is not the same as being good at research.** Research tasks are
  multiple-choice questions about the code. The small model clears that bar, yet in a real tool loop it
  answered that a file it had just been asked about did not exist. Before a table is trusted for a coding
  tool's traffic, the evals need tasks that exercise tool use. They now have them, and on those tasks the
  same model passes under half of the research questions and none of the build or verify tasks.
- **A test can leak its own answer.** The research questions listed each option with the file it lives
  in, and for 22 of 40 questions the file name alone picked the right one. The build step now counts
  such questions, and tool-use research options are bare names.
- **A sleeping laptop looks like a hung system.** One test appeared to stall for 75 minutes; the machine
  had gone to sleep. Long runs are now kept awake, and the engine is being taught to discard attempts that
  span a sleep.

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

- **An account with a provider that hosts open-weight models:** until one is used, `hosted` backends are
  tested against a local model server and stand-ins only, and every document that mentions them must say so.
- **A frontier-model key or sign-in (Phases 1 and 4):** until one is available, the frontier leg is tested
  against a stand-in only, and every document that mentions it must say so.
- **Docker (Phase 3):** for sealed eval containers.
