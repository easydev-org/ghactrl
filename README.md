# ghactrl

Drive a GitHub Actions job **live** from outside it, and publish a service running inside the job.

This README is the **end-to-end setup** for using ghactrl as a runner factory with the
[gha-runner](https://github.com/easydev-org/gha-runner) reusable workflow: fork the repos, create a
GitHub App, put the secrets on the org, write one `ci.py`, and dispatch.

> 中文版见 **[README.zh-CN.md](README.zh-CN.md)**。

---

## Contents

1. [The model in one picture](#1-the-model-in-one-picture)
2. [What you need](#2-what-you-need)
3. [Fork / use the repos](#3-fork--use-the-repos)
4. [Create a GitHub App (for cross-repo dispatch)](#4-create-a-github-app-for-cross-repo-dispatch)
5. [Put the App vars + secrets on the org](#5-put-the-app-vars--secrets-on-the-org)
6. [Run a relay (two modes)](#6-run-a-relay-two-modes)
7. [A business repo: one `ci.py` + one workflow](#7-a-business-repo-one-cipy--one-workflow)
8. [Dispatch and watch](#8-dispatch-and-watch)
9. [The CLI, standalone (live console)](#9-the-cli-standalone-live-console)
10. [Troubleshooting](#10-troubleshooting)

---

## 1. The model in one picture

```
business repo (yours)                    gha-runner (org factory)              child runners
──────────────────────                   ────────────────────────              ─────────────
ci.py   (defines every Task)             orchestrate.yml                        console-child.yml
ci.yml ── uses: .../orchestrate.yml ───▶  • downloads ghactrl-orchd (release)    • checkout + ghactrl action
            path/entry/targets             • starts a relay + cloudflared tunnel • agent dials the relay
                                           • dispatches console-child.yml   ───▶ • runs the Python Jobs
                                             into gha-runner (App token)            the orchestrator drives
                                           • drives each child the moment it appears
```

- A **business repo** writes only Python (`ci.py`) and a one-job workflow that calls the reusable
  `orchestrate.yml`. It writes **no** `actions/checkout`, **no** App-token step, **no** runner labels.
- **gha-runner** is the org-owned "runner factory": it owns the orchestration (relay, tunnel, dispatch,
  driving the children).
- **ghactrl** provides the three binaries: `ghactrl-orchd` (the orchestrator daemon that
  `orchestrate.yml` downloads), `ghactrl-agent` (inside each child), and `ghactrl-cli` (your machine,
  for a standalone live console).

Everything that runs is a **Task** made of **Jobs**, and the OSes live in Python (`Task(os="...")`), not
in YAML.

---

## 2. What you need

| thing | why |
|---|---|
| an **org** (or a user) that owns the repos | App install + shared secrets live here |
| **gha-runner** repo reachable | the reusable workflow body |
| **ghactrl** releases reachable | `orchestrate.yml` downloads `ghactrl-orchd-<os>-<arch>`; children download `ghactrl-agent-<os>-<arch>` |
| a **GitHub App** installed on the org | `GITHUB_TOKEN` cannot dispatch to **another** repo; the App mints a short-lived token scoped to `gha-runner` |
| a **relay** (optional) | `''` = a per-run quick tunnel (simplest); or a shared `wss://` server you run |

> The quick tunnel (`relay: ''`, the default) needs **no** relay host and **no** operator key - perfect
> for a first run. A shared relay is for watching many runs from one CLI; see [§6](#6-run-a-relay-two-modes).

---

## 3. Fork / use the repos

You do **not** have to fork: `orchestrate.yml@main` and `action@main` reference the public
`easydev-org` repos directly. To run your **own** version, fork these into your org:

1. **`gha-runner`** — the reusable workflow (`orchestrate.yml`, `console-child.yml`) + the Python SDK
   (`sdk/gharunner`). Fork it; the workflow hardcodes `FACTORY_REPO: easydev-org/gha-runner` /
   `repositories: gha-runner` — change those to your fork if you forked.
2. **`ghactrl`** — the binaries. Either use the released assets (`ghactrl-orchd-*`, `ghactrl-agent-*`)
   from `easydev-org/ghactrl` releases, or fork + cut your own release (push a `v*` tag; the `release`
   workflow builds every asset via the Makefile).

A **business repo** then needs exactly two files (see [§7](#7-a-business-repo-one-cipy--one-workflow)).

---

## 4. Create a GitHub App (for cross-repo dispatch)

The orchestrator runs in **your business repo's** workflow, but it must **dispatch a workflow in
`gha-runner`** (a different repo). The caller's `GITHUB_TOKEN` cannot do that, so we use a GitHub App
whose token is minted per run and scoped to `gha-runner` only.

1. **Create the App** — org → *Settings → Developer settings → GitHub Apps → New GitHub App*.
   - Name: e.g. `my-runner-factory`.
   - Homepage: anything.
   - **Webhook**: uncheck *Active* (not needed).
   - **Repository permissions**:
     - **Actions: Read and write**  ← required (dispatch + cancel child runs, read status)
     - **Contents: Read-only**      ← the child checks out repos
     - **Packages: Read and write** ← only if your Jobs push/pull OCI artifacts on ghcr
   - **Where can this App be installed**: *Only on this account* (your org).
   - Create.
2. **Install it** — on the App page: *Install App → Install* on your org; choose **Only select
   repositories → `gha-runner`** (the App only needs `gha-runner`).
3. **Note the App ID** — shown at the top of the App page (`App ID: 123456`). This becomes the variable
   `RUNNERS_APP_ID`.
4. **Generate a private key** — *App page → Private keys → Generate a private key*. A `.pem` downloads.
   Its whole contents become the secret `RUNNERS_APP_PRIVATE_KEY`.

> A fine-grained PAT with *Actions: write* on `gha-runner` also works, but the App token auto-rotates and
> is the recommended path; `orchestrate.yml` uses `actions/create-github-app-token`.

---

## 5. Put the App vars + secrets on the org

Put these at **org level** (so every business repo inherits them) — org → *Settings → Secrets and
variables → Actions*:

| kind | name | value |
|---|---|---|
| **Variable** | `RUNNERS_APP_ID` | the App ID from [§4](#4-create-a-github-app-for-cross-repo-dispatch) (e.g. `123456`) |
| **Secret** | `RUNNERS_APP_PRIVATE_KEY` | the **entire** `.pem` file contents (including the BEGIN/END lines) |
| **Secret** *(optional)* | `GHACTRL_OPERATOR_KEY` | only if you use a **shared** relay ([§6](#6-run-a-relay-two-modes)); the relay's operator key |

A business repo calls the workflow with `secrets: inherit`, so it receives these org secrets/vars.
(If you prefer per-repo scope, add the same names under that repo's *Settings → Secrets and variables*.)

The reusable workflow reads exactly:
`vars.RUNNERS_APP_ID`, `secrets.RUNNERS_APP_PRIVATE_KEY`, and (optional) `secrets.GHACTRL_OPERATOR_KEY`.

---

## 6. Run a relay (two modes)

The reusable workflow has a `relay` input, which selects one of two placements:

### A. Quick tunnel — `relay: ''` (default, zero infrastructure)

`orchd` starts an **in-process relay** and a `cloudflared` **quick tunnel** for the duration of the run.
Children dial the public `wss://…trycloudflare.com` URL. No relay host, no operator key, no secrets
beyond the App. **This is the right choice to start.**

### B. Shared relay — `relay: wss://relay.example.com/ws`

Run a long-lived relay so a **local `ghactrl-cli`** can watch/drive **any** run that uses that relay
(`ghactrl-cli task watch`, `task logs`, `task ls`). Setup:

```sh
# on a host reachable from the internet, behind TLS that forwards WebSocket + HTTP:
export GHACTRL_OPERATOR_KEY=<a long random secret>     # the operator key
export GHACTRL_ADDR=wss://relay.example.com/ws         # the public wss:// runners dial
ghactrl-server -http :8080
```

Then pass `relay: wss://relay.example.com/ws` to the workflow **and** store the same key as the org secret
`GHACTRL_OPERATOR_KEY` ([§5](#5-put-the-app-vars--secrets-on-the-org)). See
[`deploy/deploy.sh`](deploy/deploy.sh) for a full systemd + Cloudflare-tunnel deployment, and
[docs/tunnel-modes.md](docs/tunnel-modes.md) for the topology.

> The relay is **in-memory**: a relay restart drops in-flight consoles. Secrets/jobs/jobnames do not
> survive it.

---

## 7. A business repo: one `ci.py` + one workflow

A business repo has exactly two files:

```
your-repo/
├── ci.py                          # THE orchestration: defines every Task; pick a subset per dispatch
└── .github/workflows/ci.yml       # ONE reusable-workflow call
```

**`.github/workflows/ci.yml`** — the whole workflow:

```yaml
name: ci
on:
  workflow_dispatch:
    inputs:
      targets: { description: "all | name | a,b", required: false, default: all }

jobs:
  ci:
    # the orchestrator dispatches child runs + may publish to ghcr, so GRANT these
    # (a called workflow cannot exceed the caller's permissions):
    permissions:
      actions: write
      contents: read
      packages: write
    uses: easydev-org/gha-runner/.github/workflows/orchestrate.yml@main   # or YOUR fork
    with:
      path: .          # folder holding ci.py (+ any modules/data it imports)
      entry: ci.py     # entry script inside `path` (default ci.py)
      targets: ${{ github.event.inputs.targets || 'all' }}
      relay: ''        # '' = quick tunnel; or wss://relay.example.com/ws
    secrets: inherit
```

**`ci.py`** — declares a `Plan` of `Task`s and runs it. Minimal example:

```python
from gharunner import AsyncOrchestrator
from gharunner.plan import Plan, Task, Job

def build_plan() -> Plan:
    plan = Plan()
    plan.add(Task("hello", os="ubuntu-latest", jobs=(
        Job("say", kind="shell", shell="echo hello from $(uname -srm)"),
    )))
    # a preset is a named RUN SET you can dispatch by name
    plan.preset("all", ["hello"])
    return plan

async def main() -> int:
    plan = build_plan()
    async with AsyncOrchestrator.from_env() as o:   # GHA_CONTROL is set by the workflow
        results = await plan.run(o)                 # targets come from GHA_TARGETS
    return 0 if all(r.ok for r in results.values()) else 1

if __name__ == "__main__":
    import asyncio, sys
    sys.exit(asyncio.run(main()))
```

See [`gha-runner/examples/business-repo/`](https://github.com/easydev-org/gha-runner/tree/main/examples/business-repo)
for a runnable pair, and the [`gharunner` SDK](https://github.com/easydev-org/gha-runner/tree/main/sdk/gharunner)
for the full `Task`/`Job` API (`kind=shell|python|node|pip|docker|oci|file|…`, `needs`, `repeat`,
`upload`, presets, capabilities).

---

## 8. Dispatch and watch

From the **Actions** tab of your business repo → the `ci` workflow → *Run workflow*, choose `targets`
(`all`, a preset name, or a task name). Or from the CLI:

```sh
gh workflow run ci.yml -R your-org/your-repo --ref main -f targets=all
```

Watch it:

```sh
# GitHub's own view (works always):
gh run list -R your-org/your-repo --workflow ci.yml --limit 1
gh run view <run-id> -R your-org/your-repo --log

# OR, with a SHARED relay (§6B), live from the ghactrl CLI (no waiting for GitHub's job log):
ghactrl-cli task watch --job <jobname> --server wss://relay.example.com/ws
```

---

## 9. The CLI, standalone (live console)

Separately from the orchestration, ghactrl can drive **one** running job live from your machine — useful
for a "console" workflow (a dedicated job that is just `checkout` + the ghactrl action).

```sh
# install the CLI (release asset, or `make build-cli`)
ghactrl-cli config set server https://relay.example.com
ghactrl-cli config set github_token ghp_xxx      # Actions:write on the target repo
ghactrl-cli config set name  agent-A
ghactrl-cli config set email agent-A@users.noreply.github.com
mkdir -p ~/.config/ghactrl && printf '%s' '<operator key>' > ~/.config/ghactrl/key && chmod 600 ~/.config/ghactrl/key

ghactrl-cli register                              # register the display identity (once)
ghactrl-cli install-workflow                      # writes .github/workflows/console.yml (checkout + action)
ghactrl-cli target add mysite --repo org/site --workflow console.yml --ref main
ghactrl-cli dispatch --target mysite --job myjob --user agent-A
ghactrl-cli operator --job myjob --exec "uname -a"   # run a line, print its output
ghactrl-cli operator --job myjob                     # interactive
ghactrl-cli run --job myjob --line "make -j8 2>&1"   # async: prints a job id at once
ghactrl-cli task ls --job myjob
ghactrl-cli task logs --job myjob --id j1
```

The console workflow must declare the dispatch inputs `jobname`, `secret`, `server` (required) and
`os`, `proxy-target`, `max-runtime` (optional) — see
[`action/examples/console-one.yml`](action/examples/console-one.yml). The action runs the agent in the
**foreground**, so that step *is* the console.

Full command list is at the bottom of this file.

---

## 9a. Sandboxes and `debug=true` (lingering runners)

A **sandbox** is an ordinary console runner you keep alive and mark `idle` — a throwaway machine of any
hosted OS/arch you can drive anytime:

```sh
# one command: dispatch a lingering runner, wait for the agent, mark it idle, print its jobname
ghactrl-cli sandbox --os linux/amd64 --target mysite      # or --repo R --workflow W
# -> prints the jobname (also on stdout, so: j=$(ghactrl-cli sandbox --os macos/arm64 ...))

ghactrl-cli run --job <jobname> --line "sw_vers; uname -a"  # drive it — no attach needed
ghactrl-cli task ls --job <jobname>                          # list its tasks
ghactrl-cli ps                                               # all connected runners + state
```

`--os` accepts `linux/amd64` (ubuntu), `linux/arm64`, `windows/amd64`, `windows/arm64`, `macos/arm64`,
`macos/amd64`, or any self-hosted label. `--runtime SECONDS` bounds how long it lingers.

`ghactrl-cli ps` shows the relay registry's **state machine** per connected runner:

| state | meaning |
|---|---|
| `running` | an agent is attached (a task may be running) |
| `idle` | an agent is attached but NO task is running — a sandbox, or a debug-held failure |
| *(absent)* | the runner disconnected (= stopped) |

Every command dials the agent on its own — there is **no `attach`**; just `run --job … --line …`.

**`debug=true`** on a dispatch of your `ci` workflow keeps the runner of a **FAILED** task alive and
`idle` (a task that *succeeds* still finishes and is cleaned up). Then inspect the live machine:

```yaml
# in ci.yml's `with:` (or the workflow_dispatch input)
      debug: true
```

```sh
ghactrl-cli ps                      # the failed runner shows state=idle
ghactrl-cli run --job <jobname> --line "cat /tmp/build.log | tail -50"
```

(Debug-held runners survive only when the run uses a **shared relay** — `relay: wss://…`; in quick-tunnel
mode the orchestrator's tunnel dies with the run.)

---

## 10. Troubleshooting

| symptom | cause / fix |
|---|---|
| `Could not create token: ... app not installed` | the App is not installed on the org, or `RUNNERS_APP_ID` / `RUNNERS_APP_PRIVATE_KEY` are wrong ([§4](#4-create-a-github-app-for-cross-repo-dispatch), [§5](#5-put-the-app-vars--secrets-on-the-org)) |
| `Resource not accessible by integration` when dispatching the child | the App lacks **Actions: write** on `gha-runner`, or is not scoped to it |
| `manifest 404` pulling an OCI artifact | the App/repo lacks **Packages** access, or the tag was never published |
| children never appear | the App token has no access to `gha-runner`, or the child workflow name/ref is wrong |
| `orchd did not come up` | the `ghactrl_version` release has no `ghactrl-orchd-linux-amd64` asset (check the release) |
| a run hangs at "spawn/wait" | the App token expired on a very long run — keep runs under ~1h, or split them |
| `entry 'ci.py' not found` | `path`/`entry` in your `ci.yml` do not point at your `ci.py` |

---

## Commands (CLI)

```
config set <server|github_token|name|email> <value>
config show
target add <alias> --repo R --workflow W [--ref main] [--os LABEL]
target ls
register [--name N --email E --avatar U]
install-workflow [--dir REPO] [--name console.yml] [--force]
dispatch --job J [--user U] [--target T | --repo R --workflow W] [--os LABEL] [--server S] [--token T] [--input K=V ...]
operator --job J [--exec L] [--setproxy TARGET] [--server S]
run --job J --line L [--lang LANG --file F] [--env K=V ...] [--cwd D] [--wait] [--server S]
task ls|get|kill|logs --job J [--id ID] [--server S]
task watch --job <prefix> [--server S]        # live table of child runners + their jobs (shared relay)
sandbox --os linux/amd64 [--target T] [--runtime SEC]   # dispatch a lingering idle runner; prints jobname
ps                                             # connected runners + state (running|idle)
```

Every flag overrides the config file for that one run.

---

## Notes

- The `name`/`email` you register are only a **label** for the job's git authorship and display; the
  security boundary is the operator key.
- A `jobname` must be unused; dispatch refuses a repeat so two consoles cannot collide. It is also the
  public subdomain for the proxy.
- **The relay is in-memory**: secrets, jobs and jobnames live in the relay process; a restart drops
  in-flight consoles (dispatch again with a new jobname).
- The orchestration reads **no** long-lived PAT: only the App token (minted per run) + the caller's
  `GITHUB_TOKEN`.
