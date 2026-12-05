# ghactrl

Drive a GitHub Actions job live from outside it, and publish a service running inside the job.

Three binaries:

| binary | where |
|---|---|
| `ghactrl-server` | a host you run, reachable from the internet |
| `ghactrl-agent` | inside a job (the runner-side action downloads it) |
| `ghactrl-cli` | your machine |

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
          release: v0.0.7
          proxy-target: ${{ inputs.proxy-target }}
      - run: sleep 3600        # keep the job open while you work; otherwise it ends and the agent stops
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

# list every task on the job
ghactrl-cli task ls --job myjob
#   t3f9k2   running  exit=0    pid=12345  make -j8 2>&1

# read a task's output by id (streams as it grows; prints from the start)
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

`operator --exec` is just sugar for `run --wait`, and interactive `operator` starts one task per line
and prints each result as it finishes — several can run at once.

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
run --job J --line L [--cwd D] [--wait] [--server S]     start a task; print its id (async)
task ls|get|kill|logs --job J [--id ID] [--server S]     inspect/stop a task by id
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
- **Every command is an async task.** Starting a line returns a task id at once; the command runs in its
  own process group and writes output to a file, so you read it by id (`task logs/get`) and can kill it
  (`task kill`, which takes the whole process tree) — while it runs or after. Long commands and
  `nohup … &` background jobs never block the agent or another command: `nohup python3 job.py >log 2>&1 &
  echo started` returns `started` immediately (output goes to a file, not a pipe, so a background
  grandchild holding the write end cannot stall it). Tasks live for the life of the agent process, so
  their results survive a reconnect.
