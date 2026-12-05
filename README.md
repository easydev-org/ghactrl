# ghactrl

Drive a GitHub Actions job live from outside it, and publish a service running inside the job.

Three binaries:

| binary | where |
|---|---|
| `ghactrl-server` | a host you run, reachable from the internet |
| `ghactrl-agent` | inside a job (the runner-side action downloads it) |
| `ghactrl-cli` | your machine |

## How it is put together

Two channels, on purpose:

- **Control** — the runner agent **is** an [agentkit](https://github.com/easydev-org/agentkit) server, and
  the relay is a **dumb byte pump** on this path: it forwards each WebSocket message verbatim and never
  parses it. The CLI is an agentkit client and talks to the agent **end-to-end**, so every agentkit
  capability (jobs, files, scripts, env, interfaces) works with no relay change.
- **Proxy** — the relay terminates public HTTP for `<jobname>.<domain>`, so it owns that path: a public
  request travels down a separate `role=proxy` WebSocket as an `Http` frame and is answered with
  `HttpResp` by a service inside the job.

Identity is a plain REST lookup: the agent adopts the dispatch's registered `git user.name/email` by
fetching `/ident` at start.

**The relay is a switchboard, not a router of routers.** For each `jobname` it holds one operator and one
agent and forwards bytes between exactly those two — `client → relay → agent`, never via an orchestrator.
orchd is just another operator client. See **[docs/architecture.md](docs/architecture.md)** for the full
topology, where each component runs, and the two relay placements (`-mode quick` / `-mode external`).

---

## Setup

### 1. Run the server

One binary. Set two environment variables and start it behind any TLS terminator that forwards WebSocket
and plain HTTP to it:

```sh
export GHACTRL_OPERATOR_KEY=<a long random secret>   # the key the CLI will use
export GHACTRL_ADDR=wss://relay.example.com/ws       # the public URL runners will dial
ghactrl-server -http :8080
```

Optional:

| env | meaning | default |
|---|---|---|
| `GHACTRL_SECRET_TTL_MIN` | lifetime of a one-time secret, minutes | `10` |
| `GHACTRL_MAX_CONNS` | global connection cap | `2000` |
| `GHACTRL_MAX_PER_IP` | per-IP connection cap | `30` |

### 2. Install the CLI

Download `ghactrl-cli` for your OS/arch from the releases page (or `make build`). Put it on `PATH`,
then configure it once (stored in `~/.config/ghactrl/config`):

```sh
ghactrl-cli config set server https://relay.example.com
ghactrl-cli config set github_token ghp_xxx            # needs Actions:write on the target repo
ghactrl-cli config set name  agent-A
ghactrl-cli config set email agent-A@users.noreply.github.com
```

Store the operator key (the same `GHACTRL_OPERATOR_KEY` the server has) in `~/.config/ghactrl/key`:

```sh
mkdir -p ~/.config/ghactrl && printf '%s' '<the key>' > ~/.config/ghactrl/key && chmod 600 ~/.config/ghactrl/key
```

### 3. Add the action to a workflow

The workflow must be **manual** and declare three inputs. A single job:

```yaml
name: console
on:
  workflow_dispatch:
    inputs:
      jobname: { required: true, type: string }
      secret:  { required: true, type: string }
      server:  { required: true, type: string }
      proxy-target: { required: false, type: string }

jobs:
  console:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/checkout@v4
      - uses: easydev-org/ghactrl/action@main
        with:
          release: v0.2.0
          proxy-target: ${{ inputs.proxy-target }}
          max-seconds: "3300"    # the step IS the console; it runs in the foreground until this cap
```

---

## Use

A **console** is a repository that carries ONE small workflow — `checkout` + the ghactrl action, nothing
else. You copy that workflow into each repo you want to be drivable, dispatch it from the CLI, and drive
the running job from your machine. It is a **dedicated console workflow**, not a step you drop into an
existing job: the action runs the agent in the **foreground**, so that step *is* the console and blocks
for as long as it is open.

### 1. Register an identity (once)

```sh
ghactrl-cli register
```

The name/email are a display label used for the job's `git user.name`/`user.email`.

### 2. Add the console workflow to a repository

```sh
cd /path/to/that/repo
ghactrl-cli install-workflow          # writes .github/workflows/console.yml (checkout + the action)
git add .github/workflows/console.yml
git commit -m "add ghactrl console"
git push
```

That workflow declares three required dispatch inputs (`jobname`, `secret`, `server`) and two optional
ones (`os`, `proxy-target`). It must stay exactly like that — see
[`action/examples/console-one.yml`](action/examples/console-one.yml). The runner is chosen by the `os`
input, so **one dispatch runs on exactly one runner** (not a matrix).

### 3. Remember it as a target

```sh
ghactrl-cli target add mysite --repo org/site --workflow console.yml --ref main
# optionally pin a default runner for that target:
ghactrl-cli target add mywin  --repo org/site --workflow console.yml --os windows-latest
```

### 4. Dispatch (one job, one runner)

```sh
ghactrl-cli dispatch --target mysite --job myjob --user agent-A                 # os defaults
ghactrl-cli dispatch --target mysite --job myjob --user agent-A --os macos-latest
ghactrl-cli dispatch --target mysite --job myjob --user agent-A --input key=val  # extra inputs
```

`dispatch` mints the one-time secret on the server, prints `job=… secret=… addr=… expires=…`, then calls
GitHub to start the workflow. The `jobname` must be unused (a repeat is refused).

### 5. Drive it from your machine

```sh
ghactrl-cli operator --job myjob --exec "uname -a"       # Linux/macOS: run and show output
ghactrl-cli operator --job myjob --exec "systeminfo"      # Windows (cmd syntax)
ghactrl-cli operator --job myjob                          # interactive
```

This is the whole point: the operator drives the agent **regardless of the runner's OS or CPU** — Windows,
macOS (Apple Silicon or Intel) and Linux agents all dial the same server and are driven the same way.

#### Commands are jobs (native async) — the control channel is agentkit

The runner agent **is** an [agentkit](https://github.com/easydev-org/agentkit) server, and the relay
on this channel is a **dumb byte pump**: the CLI talks to the agent end-to-end, so every agentkit op
(jobs, files, scripts, env, interfaces) works with no relay change.

Every line is started as a **job**: the agent replies at once with a job id, runs it in its own
process group, writes its output to a file, and you can read/stop it by id — while it runs or after.
So a long command, or a `nohup … &` background job, never blocks you and never blocks another command.

```sh
# start a task and get its id immediately (prints the id on stdout)
id=$(ghactrl-cli run --job myjob --line "make -j8 2>&1")

# list every job on the job (id, state, exit, pid, command)
ghactrl-cli task ls --job myjob
#   j1           exited   exit=0    pid=12345  make -j8 2>&1

# read a job's output by id (streams as it grows; prints from the start)
ghactrl-cli task logs --job myjob --id "$id"

# one-shot state + all output so far (works while running)
ghactrl-cli task get --job myjob --id "$id"

# stop it (kills the whole process group, children included)
ghactrl-cli task kill --job myjob --id "$id"

# start and wait in one call (what `operator --exec` does)
ghactrl-cli run --job myjob --line "df -h" --wait

# run a COMPLETE script (python/node/bash/...), not a shell line:
ghactrl-cli run --job myjob --lang python3 --file ./check.py --wait
ghactrl-cli run --job myjob --lang bash --line 'set -e; echo hi' --env TOKEN=abc --wait
```

`operator --exec` is just sugar for `run --wait`, and interactive `operator` starts one job per line
and prints each result as it finishes — several can run at once.

Because the control channel is agentkit end-to-end, the agent also exposes agentkit's own operations:

- **Scripts** — `run --lang python3|node|bash|sh|pwsh|powershell|... --file F` (or `--line`) sends a
  whole program; the agent writes it with the right extension and runs it with that interpreter.
- **Environment** — `--env K=V` (repeatable) is *added* to the agent's environment (PATH kept).
- **Files** — small read/write/stat/list/delete/move/copy, and streamed upload/download for large files
  (chunked, with a `sha256` the agent computes on the way in). See the agentkit client API.
- **Interfaces** — `net_ifaces` returns every interface and address in one shape on every OS.

### 6. Publish a service running inside the job (optional)

```sh
ghactrl-cli operator --job myjob --setproxy http://localhost:8080   # -> https://myjob.<visitor-domain>
ghactrl-cli operator --job myjob --setproxy ""                       # stop publishing
```

---

## Verified on every GitHub-hosted runner family

The same action, downloaded and run natively, has been driven end-to-end from a local CLI on:

| runner | arch | shell the agent uses |
|---|---|---|
| `ubuntu-latest` / `ubuntu-26.04-arm` | amd64 / arm64 | `bash -c` |
| `windows-latest` / `windows-11-arm` | amd64 / arm64 | `cmd.exe /d /s /c` |
| `macos-latest` / `macos-26-intel` | arm64 / amd64 | `bash -c` |

Only the agent is platform-specific; its sole difference is the shell it runs an operator's line in.
(`action.yml` maps `RUNNER_OS=macOS` to the `darwin` asset name, and runs the agent in the foreground so
no `setsid` is needed.)

On a real `ubuntu-latest` runner, the full flow was driven from a local CLI: a shell command, a Python
**script** with `--env`, an async job (id returned at once, output tailed by offset), `task ls`, unique
job ids across separate CLI invocations, and `--setproxy` making a service inside the job answer at
`https://<jobname>.<visitor-domain>` (HTTP 200).

---

## Adding a console to a repository

Every repo that should be drivable has ONE small workflow (a **dedicated console workflow**, not a step
inserted into existing jobs - the step blocks for as long as the console is open). It is just
`checkout` + the ghactrl action; `ghactrl-cli install-workflow` writes it. The runner is chosen by the
`os` dispatch input, so one dispatch runs on one runner (not a matrix). See
[`action/README.md`](action/README.md) and [`action/examples/console-one.yml`](action/examples/console-one.yml).

---

## Commands

```
config set <server|github_token|name|email> <value>
config show
target add <alias> --repo R --workflow W [--ref main] [--os LABEL]
target ls
register [--name N --email E --avatar U]
install-workflow [--dir REPO] [--name console.yml] [--force]
dispatch --job J [--user U] [--target T | --repo R --workflow W] [--os LABEL] [--server S] [--token T] [--input K=V ...]
operator --job J [--exec L] [--setproxy TARGET] [--server S]
run --job J --line L [--lang LANG --file F | --line L] [--env K=V ...] [--cwd D] [--wait] [--server S]
                                                          start a job; print its id (async)
task ls|get|kill|logs --job J [--id ID] [--server S]      inspect/stop a job by id
```

Every flag overrides the config file for that one run.

---

## Notes

- The `name`/`email` you register are only a **label** used for the job's git authorship and display;
  anyone who can reach the server may reuse a name. The security boundary is the operator key.
- The `jobname` must be unused; dispatch refuses a repeat so two consoles cannot collide. It is also the
  public subdomain for the proxy.
- A dispatch prints the jobname, secret, address and expiry before it calls GitHub, so a failed dispatch
  does not lose the secret.
- **Every command is an async job.** Starting a line returns a job id at once; the command runs in its
  own process group and writes output to a file, so you read it by id (`task logs/get`) and can kill it
  (`task kill`, which takes the whole process tree) — while it runs or after. Long commands and
  `nohup … &` background jobs never block the agent or another command: `nohup python3 job.py >log 2>&1 &
  echo started` returns `started` immediately (output goes to a file, not a pipe, so a background
  grandchild holding the write end cannot stall it). Job ids are unique across the agent's whole life,
  so two CLI invocations never collide, and a job survives a reconnect.
- **The server is in-memory.** Secrets, jobs and the jobname registry live in the relay process; a relay
  restart drops in-flight consoles (dispatch again with a new jobname).
