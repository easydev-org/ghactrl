# Architecture: who talks to whom

This is the reference for **where each component lives and how a frame travels**. Most confusion
comes from assuming a chain like `cli → relay → orchd → runner` — that chain does not exist. The relay
pairs an **operator** with an **agent** for one `jobname` and forwards bytes between exactly those two.

## The one rule: relay is a switchboard, not a router of routers

For each `jobname` the relay holds **at most one operator and one agent**, and forwards:

| direction | code | delivered to |
|---|---|---|
| operator → agent | `ag.enqueue(msg)` | the agent of that jobname |
| agent → operator | `op.enqueue(msg)` | the operator of that jobname |

It never inspects or re-routes to a "controller". **orchd is not in the forwarding path.** orchd is
just *another operator client* — it dials the relay with a jobname, exactly like the local CLI does.

```
local CLI   ──WS──▶ ┌──────── relay ────────┐ ◀──WS── runner A's agent
                    │  jobname A: op + agent │
orchd       ──WS──▶ │  jobname B: op + agent │ ◀──WS── runner B's agent
                    └────────────────────────┘
   both are operator clients; each connection is bound to ONE jobname and talks to ONE agent.
```

So:
- **relay can serve every runner** — one `jobname` per runner.
- **one operator connection controls exactly one runner** — its `jobname`.
- **orchd has no privilege** over the CLI; both need `role=operator` + `jobname` + the operator key.

## Components, and where they run

| component | what it is | where it runs | lifetime |
|---|---|---|---|
| **relay** (`internal/relay`, `cmd/server`) | switchboard: pairs operator↔agent by jobname, forwards frames; also the public-subdomain HTTP proxy | (a) embedded in **orchd** (quick mode), or (b) a standalone **`ghactrl-server`** on a host (external mode) | embedded: one orchestration run; server: long-lived |
| **orchd** (`cmd/orchd`) | orchestrator daemon: embeds a relay (quick) or uses a shared one (external), dispatches child runs, drives them, serves a control API | the **orchestrator runner / machine** (never "on the relay box" as a service) | one orchestration run |
| **agent** (`cmd/agent`) | runs jobs/files/scripts on the machine being controlled; dials OUT to a relay | inside each **runner** (GitHub job) | that runner's job (≤6h) |
| **CLI** (`ghactrl-cli`) | operator client: register / dispatch / operator / run / task | your laptop | — |
| **Python SDK** (`gharunner`) | talks to orchd's loopback control API to spawn/run/cancel | same job as orchd | — |

**The relay is never "the orchestrator".** The dedicated `ghactrl-server` on a host is only the
switchboard; orchd is what spawns and drives runners, and it runs where the orchestration is triggered.

## Two relay placements (`orchd -mode`)

The orchestration is identical in both; only *where the relay lives and where the public address comes
from* changes.

### quick (default) — self-contained, per-run

```
orchestrator runner (GitHub)
  python orch.py ──control API──▶ orchd ──(embeds)── relay ◀── cloudflared quick tunnel ──▶ wss://<random>.trycloudflare.com
                                   │
                                   └─ workflow_dispatch ─▶ child runners
child runner: agent ──dials──▶ wss://<random>.trycloudflare.com  (the orchd's tunnel)
```
- No host, no account. Each orchestration gets its **own** random domain → unlimited concurrent jobs,
  no named-tunnel quota.
- Domain is fixed **within** the run, but if cloudflared restarts it changes and agents lose the way
  back → best for **short** tasks.
- The random domain + random operator key are private to that orchd run — **not meant for a human to
  dial by hand.**

### external — one shared relay server, many orchestrations (old architecture)

```
shared host:  ghactrl-server  (fixed wss://relay.example.com/ws, long-lived)
orchestrator: orchd -mode external -relay-base https://relay.example.com -public wss://relay.example.com/ws
                (embeds NO relay, starts NO tunnel — just uses the server)
child runner: agent ──dials──▶ wss://relay.example.com/ws
```
- **One** fixed address serves **any number** of concurrent orchestrations, isolated by jobname. No
  named tunnel per orchestration.
- Fixed address ⇒ an agent that drops reconnects to the SAME url and resumes ⇒ good for **long**
  tasks (up to the runner's 6h limit).
- This is also what lets a **human** drive runners from their laptop: point the CLI at the same server.

## How the pieces drive a run (external mode, end to end)

```
1. orchd calls GitHub API workflow_dispatch for each target  → child runs start
2. each child's agent dials  wss://relay.example.com/ws?role=runner&jobname=J&secret=S&inst=I
3. orchd (an operator client) dials the same relay for jobname J and sends exec/job frames
4. relay forwards:  orchd ⇄ agent(J)     (directly — not via any other component)
5. agent runs the job, writes output to a file; orchd reads it back by offset; artifacts stream over
   the same agent connection (agentkit file transfer)
6. when done, orchd cancels the child run (releases the runner); if orchd dies, the agent's
   -max-downtime makes it exit on its own
```

## The gotchas this document exists to prevent

1. **There is no `cli → relay → orchd → runner` chain.** It is `client → relay → agent` directly. orchd
   is a client, not an intermediary.
2. **The operator slot is unique per jobname.** If the CLI connects as operator for a jobname that
   orchd is already driving, it **replaces** orchd's operator connection (and vice versa). Do not drive
   the same jobname from two operator clients at once.
3. **The dedicated `ghactrl-server` is only the switchboard.** It has no `/spawn` `/run` `/cancel`; those
   are orchd's. The server cannot start or orchestrate runners.
4. **quick mode is for automation, not for a human to dial.** Its domain and key are random and live
   only inside the orchestrator run. To drive by hand, use external mode (a fixed server).
5. **`-max-downtime` is what guarantees a child exits when its control side is gone.** With quick
   tunnels, a cloudflared restart changes the domain and orphans agents; the downtime exit is the
   safety net that ends their jobs instead of leaving them reconnecting forever.
