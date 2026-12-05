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
          release: v0.0.3
          proxy-target: ${{ inputs.proxy-target }}
      - run: sleep 3600        # keep the job open while you work; otherwise it ends and the agent stops
```

---

## Use

Register an identity once:

```sh
ghactrl-cli register
```

**Add a console to a repository.** A console is a small dedicated workflow (checkout + the action) that
you copy into each repo you want to drive. The CLI writes it for you:

```sh
cd /path/to/that/repo
ghactrl-cli install-workflow          # writes .github/workflows/console.yml
git add .github/workflows/console.yml && git commit -m "add ghactrl console" && git push
```

Then remember it as a named target (optionally with a default runner OS):

```sh
ghactrl-cli target add mysite --repo org/site --workflow console.yml --ref main
ghactrl-cli target add mywin  --repo org/site --workflow console.yml --os windows-latest
```

**Dispatch** (mints the secret and starts the workflow on ONE runner):

```sh
ghactrl-cli dispatch --target mysite --job myjob --user agent-A
```

**Drive it** from your machine (works whatever the runner's OS):

```sh
ghactrl-cli operator --job myjob --exec "df -h; nproc"
```

**Publish a service** running inside the job at `https://myjob.<your-visitor-domain>`:

```sh
ghactrl-cli operator --job myjob --setproxy http://localhost:8080
ghactrl-cli operator --job myjob --setproxy ""                    # stop
```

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
