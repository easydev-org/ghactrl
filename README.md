# ghactrl

Three static binaries, one shared protobuf protocol:

| binary | where | what |
|---|---|---|
| `ghactrl-server` | a box behind Cloudflare | the relay: control console + service bind, one WebSocket per job |
| `ghactrl-agent` | inside a GitHub Actions job | connects with a one-time secret, sets git identity, runs commands, forwards a local service |
| `ghactrl-cli` | an operator's machine | register a user, dispatch a job (mints the secret), drive the console |

## The model, end to end

```
register (once)     ghactrl-cli register --name agent-A --email a@x   -> a display user, no credential
dispatch (per job)  ghactrl-cli dispatch --job myjob --user agent-A --repo org/repo --workflow dev-console.yml
                      server /secret {jobname,user} -> one-time SECRET (10 min, single use; jobname must be free)
                      server /info               -> the public wss:// address
                      gh workflow run  -f jobname=myjob -f secret=S -f server=ADDR
agent (in the job)  ghactrl-agent -server ADDR -job myjob -secret S [-proxy http://localhost:8080]
                      adopts git user.name/email from the registered user; runs the operator's commands;
                      forwards  <jobname>.<visitor domain>  to the proxy target
operator (CLI)      ghactrl-cli operator --server ADDR --job myjob [--exec "L"] [--setproxy http://localhost:8080]
                      drives the console (Bearer <fixed operator key>); switches the proxy target at runtime
```

- **One WebSocket carries control AND proxy.** The public subdomain `<jobname>.<visitor domain>` is the
  same job; no second connection.
- **The secret is single-use and short-lived.** The first agent consumes it; the same agent may
  reconnect; a different one is refused. It rides in the dispatch inputs (public on the run page), so it
  is best-effort "the real CI uses it first" (phase one has no OIDC).
- **Two credentials, kept apart:** the agent uses the one-time *secret*; the CLI's operator connection
  uses a fixed *operator key* (`GHACTRL_OPERATOR_KEY` on the server, the same value in
  `~/.config/ghactrl/key`). Phase one has no user auth: anyone may register/reuse a name.

## Build

```sh
make build          # dist/ghactrl-{server,agent,cli}-linux-amd64  (static, CGO off)
make proto          # regenerate protocol/gen from protocol/ghactrl.proto (gen/ is committed)
```

## Server config (env)

| var | meaning |
|---|---|
| `GHACTRL_OPERATOR_KEY` | the fixed CLI key (unset = operator auth disabled) |
| `GHACTRL_ADDR` | the public `wss://…/ws` returned by `/info` |
| `GHACTRL_SECRET_TTL_MIN` | one-time secret lifetime (default 10) |
| `GHACTRL_MAX_CONNS` / `GHACTRL_MAX_PER_IP` | connection caps (default 2000 / 30) |

Deployment (systemd + Cloudflare tunnel + the visitor-domain Caddy entry) is templated under `deploy/`.
