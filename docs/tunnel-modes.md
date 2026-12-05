# Two modes for the public address: quick tunnel vs relay

Every orchestration needs one thing: a **public `wss://`** the child agents can dial (they sit behind
NAT and cannot be reached directly). `orchd` has two ways to provide it.

| | `-mode quick` (default) | `-mode relay` |
|---|---|---|
| Public address | random `https://xxx.trycloudflare.com` per run | **fixed** `wss://relay.example.com/ws` you supply |
| Needs an account | no | no (if you front it with your own proxy/tunnel) |
| Needs a machine / proxy | no | yes: something stable forwards that URL to orchd `-relay <addr>` |
| Address survives cloudflared restart | **no** (new random domain → old agents lost) | **yes** (same URL; agents reconnect to the same place) |
| Good for | short CI fan-out (minutes) | **long tasks (up to 6h)** where a drop must self-heal |
| Ops | zero | one常驻 proxy/tunnel fronting orchd |

## Why relay mode suits long tasks

A quick tunnel's domain is random and, if the cloudflared process ever restarts, the tunnel is
re-created under a **new** domain. Every agent that dialled the old domain is now unreachable, and
there is no way to tell them the new one — the control channel is gone. Over a long task the chance of
a restart grows, so quick tunnel is a poor fit for near-6h runs.

In relay mode the public address is **fixed**. If an agent's connection drops, it reconnects to the
SAME url and resumes — self-healing, which is exactly what a long task needs.

## Using it

Quick (no account, nothing to run):

```sh
orchd -repo org/runners -token $GITHUB_TOKEN
```

Relay (fixed address via your own proxy/tunnel in front of orchd's relay port):

```sh
# orchd binds a fixed port; Caddy / a named tunnel / any reverse proxy forwards
#   wss://relay.example.com/ws  ->  127.0.0.1:8080
orchd -repo org/runners -token $GITHUB_TOKEN \
      -mode relay -relay 127.0.0.1:8080 -public wss://relay.example.com/ws -opkey $KEY
```

In the workflow, run `orchd` on a machine that has the fixed public front (a self-hosted runner, or a
long-lived box), then keep using the Python SDK exactly as before — it does not care which mode is
behind the control API.

## The point

`mode=relay` does **not** require the old central relay to be a shared service: orchd still owns its own
embedded relay; `-mode relay` only changes **where the public address comes from** (a fixed URL you
front, instead of a random tunnel). So you keep per-run isolation AND get an address that survives a
drop.
