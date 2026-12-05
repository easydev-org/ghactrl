# The runners-repo model: one place owns runners, everyone else sends a script

Goal: **all the "start N runners on N OSes, mint their URL+secret, drive them" logic lives in ONE
repo.** Every other (business) repo writes a script and calls one fixed action.

```
business repo                      runners repo (this one)
─────────────                      ───────────────────────
ci.yml  ─┐                         run-script.yml
ci.py    └─ uses: ghactrl/action/run ──dispatch──▶  orchestrate job:
             (script contents +            - start relay (in-process)
              targets + token)             - cloudflared QUICK TUNNEL (public wss://)
                                           - dispatch console-child.yml per OS
                                           - each child: agent dials the tunnel
                                           - drive EACH child as it appears
                                           - report + artifact
```

The business job is just a **coordinator**: it runs on a tiny runner, dispatches, and waits. The real
work happens on the runners repo's child runners.

## Why the script CONTENTS are sent, not a checkout

The business action base64-encodes the script and passes it in the dispatch inputs. The child runner in
the runners repo receives the script over the agent and runs it. So:

- the runners repo **never checks out the business repo** and needs **no read access** to it;
- the only cross-repo credential is a token that can **dispatch to the runners repo** (one org secret).

That keeps the security surface to a single, auditable permission.

## What lives where

| | business repo | runners repo |
|---|---|---|
| workflow | `uses: easydev-org/ghactrl/action/run@main` | `run-script.yml`, `console-child.yml` |
| script | `ci.py` (any language agentkit runs) | — (received over the agent) |
| relay / tunnel / secret / fan-out | **none** | **all of it** |
| token | one that dispatches *to* runners repo | the repo's own `GITHUB_TOKEN` |

## Independent children (the important rule)

`cmd/orch` polls the relay's `/agents` and drives **each child the moment it appears**. It never waits
for all of them: a child that cannot start (quota, queue, failure) simply never shows up, and the
others finish normally. This is what `matrix:` cannot express — the set is decided at runtime and each
member is handled on its own schedule.

## Known trade-off: a child self-exits on a timer

A child runner cannot be told "you are done" by closing a socket (the agent reconnects by design). So the
child sets `max-runtime` and exits on its own after that many seconds. The orchestrator passes a bounded
value (default 300s) via the `max-runtime` dispatch input, so a finished child lingers at most that long.
A production build would add an explicit "exit after idle" signal to the agent; the demo keeps it simple
and bounded.

## Setup (once, in the org)

1. Keep this repo as your **runners repo** (e.g. `myorg/runners`).
2. Create a token that may dispatch workflows in it — a fine-grained PAT or a **GitHub App** token —
   and store it as a secret (e.g. `RUNNERS_DISPATCH_TOKEN`) in each business repo (or as an org secret).
3. Copy [`examples/business-repo/`](../examples/business-repo) into a business repo, adjust `targets`,
   and commit.

## Run

Business repo: push, or `gh workflow run ci.yml`. It dispatches to the runners repo, waits, and mirrors
that run's conclusion. The orchestrator uploads `orch-report.json` with per-child exit and output.
