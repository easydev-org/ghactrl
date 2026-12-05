# One orchestration, three relay placements

The orchestration (spawn / run / cancel / collect) is byte-for-byte the same everywhere: it only talks
to a `base` (an HTTP + WebSocket endpoint). What differs between architectures is **where the relay
lives**. `orchd -mode` picks that.

| mode | relay lives | public `wss://` | needs a host/account | fits |
|---|---|---|---|---|
| **quick** (default) | embedded in orchd, exposed by a cloudflared **quick tunnel** | random `xxx.trycloudflare.com`, fixed for the run | no | short CI fan-out; unlimited concurrent orch jobs (each gets its own random domain) |
| **external** | a **separate shared `ghactrl-server`** | the server's **fixed** `wss://` | one long-lived relay host | many concurrent orchd instances sharing ONE relay (old architecture); long tasks (fixed address self-heals a drop) |
| **embedded** | embedded in orchd, advertised at a fixed `-public` address fronted by your proxy | your fixed `wss://` | one stable proxy | a single long-lived orchd behind a stable proxy |

**This is the unification you asked for: quick (new) and the dedicated relay server (old) are the same
orchestrator, different `-mode`.** The Python SDK and the workflows never change.

## quick - self-contained, per-run, unlimited concurrency

```sh
orchd -mode quick -repo org/runners -token $GITHUB_TOKEN
```
Each orchestrator job starts its own embedded relay + its own quick tunnel, so N concurrent jobs get N
independent random domains and never fight over a named tunnel. The domain is fixed **within** the run.
Long tasks are weaker here: if cloudflared restarts, the domain changes and agents can't find their way
back.

## external - one shared relay server, many orchd instances (old architecture)

You keep ONE long-lived `ghactrl-server` (binds its own port, sits behind Caddy / a fixed tunnel). Many
orchd instances point at it at once; they are isolated by **jobname**. This is exactly the old model,
now driven by the same orchestrator.

```sh
# on the shared relay host:
GHACTRL_OPERATOR_KEY=$KEY GHACTRL_ADDR=wss://relay.example.com/ws ghactrl-server -http :8080

# on each orchestrator job / host:
orchd -mode external -relay-base https://relay.example.com \
      -public wss://relay.example.com/ws -opkey $KEY \
      -repo org/runners -token $GITHUB_TOKEN
```
orchd embeds no relay and starts no tunnel here - it just uses the shared server. Because the address is
fixed, an agent that drops reconnects to the SAME url and resumes: long tasks self-heal. One relay serves
any number of concurrent orchestrations; no named tunnel per orchestration.

## embedded - one stable orchd behind your proxy

`orchd -mode embedded -relay 127.0.0.1:8080 -public wss://orch.example.com/ws ...` binds the embedded
relay on a fixed port; your proxy forwards the fixed URL to it. Like external, but the relay process is
orchd itself rather than a separate server.

## Why named tunnels are not the answer

A named tunnel maps ONE hostname to ONE backend, and they are limited - so "one named tunnel per
concurrent orchestration" does not scale. The two scalable answers are:

- **quick**: unlimited concurrent tunnels (random domains), zero setup, short tasks;
- **external**: ONE shared relay (one fixed address) serving MANY orchestrations by jobname, long tasks.
