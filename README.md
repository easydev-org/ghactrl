# ghactrl

A live control console and service tunnel for GitHub Actions jobs — from outside the job, while it runs.
Three static binaries share one protobuf protocol:

| binary | runs on | what it does |
|---|---|---|
| **`ghactrl-server`** | a host reachable from the public internet | the relay: pairs an operator with a job, and forwards public HTTP to a job's local service |
| **`ghactrl-agent`** | inside an Actions job | dials OUT to the server with a one-time secret, adopts the job's git identity, runs commands, forwards a local service |
| **`ghactrl-cli`** | the operator's machine | registers an identity, dispatches a job (minting the secret), drives the console, switches the forwarded target |

The problem it solves: a GitHub-hosted runner is behind NAT — you cannot dial it. But it can dial out. The
agent dials the server and holds the connection; the operator reaches that job through the server.

---

## The model, end to end

```
register (once)      ghactrl-cli register --name agent-A --email a@x
                       server stores a display user {name,email,avatar}; no credential

dispatch (per job)   ghactrl-cli dispatch --job myjob --user agent-A --repo org/repo --workflow console.yml
                       POST /secret {jobname,user} -> a one-time SECRET (default 10 min, single use;
                                                     the jobname must be unused or the server refuses it)
                       GET  /info                  -> the public wss:// address a runner should dial
                       gh workflow run  -f jobname=myjob -f secret=S -f server=ADDR

agent (in the job)   ghactrl-agent -server ADDR -job myjob -secret S [-proxy http://localhost:8080]
                       adopts git user.name/email from the registered user;
                       runs the operator's shell lines;
                       forwards  <jobname>.<visitor domain>  to the proxy target

operator (CLI)       ghactrl-cli operator --job myjob [--exec "cmd"] [--setproxy http://localhost:8080]
                       drives the console; switches the proxy target at runtime
```

**One WebSocket per job carries everything** — the control channel (`cmd`/`out`, `setproxy`/`ack`) and the
proxy channel (`http`/`httpresp`). The public subdomain `<jobname>.<visitor domain>` *is* the job; there is
no second connection.

**Two credentials, kept strictly apart:**

| who | presents | purpose |
|---|---|---|
| the **agent** (inside the job) | the one-time **secret** | proves it is *this* dispatch's agent. It carries no authority to operate. |
| the **operator** (CLI) | a fixed **operator key** | the power to drive any console. Lives on the server and in the operator's config, never in a job. |

**The secret is single-use and short-lived.** The first agent to connect consumes it; the *same* agent may
reconnect; a *different* agent is refused. Because the secret travels in the workflow-dispatch inputs
(which are visible on the run page), this is *best effort* — the real CI normally connects within seconds.
A hard guarantee that only the genuine job consumes it would require verifying a GitHub OIDC token, which
phase one does not do.

**Phase one has no user authentication.** Anyone who can reach the server may register a display name and
reuse it. The identity is a *label* for git authorship and display, not a security boundary; the security
boundary is the operator key and the single-use secret.

---

## Install

### `ghactrl-cli` (operator machine)

Prebuilt for Linux/macOS/Windows (amd64/arm64) on the [releases](../../releases) page. Or build from source:

```sh
make build              # cross-compiles server, agent and cli for their platforms, into dist/
```

Put `ghactrl-cli` on `PATH`, then configure it once:

```sh
ghactrl-cli config set server https://relay.example.com     # your ghactrl-server's public URL
ghactrl-cli config set github_token ghp_xxx                 # a token with Actions:write on the target repos
ghactrl-cli config set name  agent-A                        # default identity
ghactrl-cli config set email agent-A@users.noreply.github.com
ghactrl-cli target add mysite --repo org/site --workflow console.yml --ref main
```

Everything is stored in `~/.config/ghactrl/config` (TOML, mode 0600 because it holds the token). **Every
flag overrides the file** for a single run. The operator key goes in `~/.config/ghactrl/key` (or
`$GHACTRL_OPERATOR_KEY`); it is the same value the server was started with.

### `ghactrl-agent` (inside a job)

You do not install it by hand — the runner-side [action](https://github.com/easydev-org/easyactions/tree/main/control)
downloads the right `ghactrl-agent-<os>-<arch>` from the ghactrl release for the runner's OS and
architecture and runs it. The workflow must be a manual dispatch that declares `jobname`, `secret` and
`server` inputs; the action reads them from the dispatch, so a push or schedule can never open a console.

### `ghactrl-server` (a host you run)

One static binary. Configure it through the environment and run it behind any TLS terminator that forwards
WebSocket and plain HTTP to it:

```sh
export GHACTRL_OPERATOR_KEY=<a long random secret>      # the fixed operator key
export GHACTRL_ADDR=wss://relay.example.com/ws          # what /info returns to a dispatching CLI
ghactrl-server -http :8080
```

| env | meaning | default |
|---|---|---|
| `GHACTRL_OPERATOR_KEY` | the fixed CLI key (unset = operator auth disabled) | — |
| `GHACTRL_ADDR` | the public `wss://…/ws` returned by `/info` | — |
| `GHACTRL_SECRET_TTL_MIN` | one-time secret lifetime, minutes | `10` |
| `GHACTRL_MAX_CONNS` | global connection cap | `2000` |
| `GHACTRL_MAX_PER_IP` | per-source-IP connection cap | `30` |

The server holds no state on disk: users, secrets and live jobs are in memory, so a restart forgets them
(secrets are short-lived anyway).

---

## Configuration reference

`~/.config/ghactrl/config` (TOML):

```toml
server = "https://relay.example.com"
github_token = "ghp_xxx"          # required by `dispatch`; no implicit `gh` fallback
name  = "agent-A"
email = "agent-A@users.noreply.github.com"

[targets.mysite]
repo     = "org/site"
workflow = "console.yml"          # the workflow file that runs the control action
ref      = "main"
```

Subcommands:

```
config set <server|github_token|name|email> <value>
config show                      # token masked
target add <alias> --repo R --workflow W [--ref main]
target ls
register                         # registers the config's name/email (or --name/--email)
dispatch --job J [--user U] [--target T | --repo R --workflow W] [--server S] [--token T]
operator --job J [--exec L] [--setproxy TARGET] [--server S]
```

`dispatch` prints the `jobname`, `secret`, `addr` and expiry **before** calling GitHub, so a failed
dispatch never loses a minted secret.

---

## The proxy (publishing a local service)

The agent's `-proxy` sets the initial target; the operator can change or clear it at runtime — no
re-dispatch:

- `ghactrl-cli operator --job myjob --setproxy http://localhost:8080` → `<jobname>.<visitor domain>`
  now proxies to `localhost:8080` inside the job.
- `--setproxy ""` clears it (the public subdomain answers `502` until set again).

A request to `<jobname>.<visitor domain>` reaches the server's HTTP listener; the server reads the first
Host label as the jobname, forwards it as an `http` frame down that job's WebSocket, and writes the
agent's `httpresp` back. Request and response bodies travel as raw bytes.

---

## The protocol

`protocol/ghactrl.proto` is the single definition. Two interfaces:

1. **WebSocket frames** — one binary message is one serialized `Frame`; the relay forwards the bytes
   verbatim. A `Frame` is a `oneof`: `attached`, `state`, `refused`, `ready`, `cmd`, `out`, `http`,
   `httpresp`, `ping`, `setproxy`, `ack`.
2. **REST (JSON)** — `POST /register`, `POST /secret`, `GET /info`, plus `GET /ws` (WebSocket) and the
   proxy listener on `/`.

Regenerate the Go bindings after editing the proto (the generated code is committed, so a normal build
does not need `protoc`):

```sh
make proto
```

---

## Testing

The repo ships a **fully local end-to-end test** in `.github/workflows/e2e.yml`: one runner starts
`ghactrl-server`, registers a user, mints a secret (and asserts the jobname is refused on reuse), starts a
local HTTP service and `ghactrl-agent` bound to it, drives a command through `ghactrl-cli operator`,
checks the proxy returns the service's body, then clears and re-sets the target. No external server, no
product repo — it proves the whole loop on a stock runner.

---

## Deployment

`deploy/` has templates only (no real domain, address or key is committed):

- `ghactrl-server.service` — a systemd unit reading `/etc/ghactrl.env`.
- `cloudflared-*.tmpl`, `Caddyfile.relay.tmpl` — a Cloudflare tunnel for the runner-facing name, and a
  wildcard-cert visitor entry, rendered by `deploy.sh` from environment variables.
- `dns.sh` — the two records (a proxied name for the runner side; a wildcard for the visitor side).

`deploy/deploy.sh` renders the templates from environment variables and installs the unit; it needs the
relay binary, the cloudflared binary, the tunnel token, and the domain names — all supplied at deploy
time, none in the repository.
