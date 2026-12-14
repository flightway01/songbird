# Sample run, 13 December 2026

Raw output behind the figures in the [roadmap](../../roadmap.md). Everything ran on one laptop
(Apple M1 Pro, 16 GB).

| File | What it is |
|---|---|
| `scores.txt` | `songbird eval scores`: two local models on tasks built from this repository's Go code and its Node prototype, tuning set, graded by the repos' own tests in the sandbox |
| `routing-table.json` | `songbird eval table`: the version 2 table written from those scores |
| `compare-prototype.txt`, `.json` | `songbird eval compare`: the prototype's 37 held-back tasks, routed through the gateway against the frontier target alone |

Read these with three limits in mind:

- **The frontier is a stand-in.** There was no frontier key on the machine, so the frontier target is the
  larger local model (`mid`, 9 billion parameters) behind the frontier backend. The comparison shows the
  measurement working; it says nothing about a real frontier model.
- **The larger model's build and verify scores measure a limit.** Its `no-code` failures in `scores.txt`
  and the 21 `cut-off` answers in the comparison ran out of output allowance or context before it finished
  reasoning. It was served with 4,096 tokens of context.
- **Both repos are our own,** and no price was configured, so cost reads as 0.
- **The research scores are one-shot and too kind.** These tasks handed the model the code in the
  prompt, and on 22 of the prototype's 40 research questions the file names beside the options gave the
  answer away. With tool-use tasks, added later the same day, the small model passed 10 of 21 research
  tasks and none of the build or verify tasks, and the table sends every kind of work to the frontier
  target. See "Tool-use tasks, and a correction" in the [roadmap](../../roadmap.md). The files here are
  kept as they were produced.

What the comparison does show: the measurement working end to end. On tasks the table never saw, the
one-shot research tasks it sent to the small local model passed 13 of 13, the same as the stand-in, in a
median 1.5 seconds against 45. Given the flaw above, that is not evidence the small model is good at
research.
