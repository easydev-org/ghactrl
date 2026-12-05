# the ghactrl console action

This action runs **ghactrl-agent** inside a job: it connects OUT to a `ghactrl-server`, adopts the job's
registered git identity, and lets an operator drive it from their machine. Optionally it publishes a
local service under `<jobname>.<visitor domain>`.

## It is a DEDICATED console workflow, not a step to drop into an existing job

The step **blocks in the foreground until the job ends** (that is the console). So do not add it in the
middle of a job that has other work to do - put it in its own workflow that does nothing else:

```yaml
# copy this into the repo you want to be drivable (a complete example is in examples/console-one.yml)
name: console
on:
  workflow_dispatch:
    inputs:
      os:               { required: false, type: string, default: ubuntu-latest }  # one runner, not a matrix
      jobname:          { required: true,  type: string }
      secret:           { required: true,  type: string }
      server:           { required: true,  type: string }
      proxy-target:     { required: false, type: string }
permissions:
  contents: write        # the console may push; drop for read-only
jobs:
  console:
    runs-on: ${{ inputs.os }}      # the dispatch input picks the runner -> exactly ONE runner per dispatch
    timeout-minutes: 60
    steps:
      - uses: actions/checkout@v4
      - uses: easydev-org/ghactrl/action@main
        with:
          release: v0.1.0
          proxy-target: ${{ inputs.proxy-target }}
          max-seconds: "3300"
```

Why `runs-on: ${{ inputs.os }}` and not a `matrix:`: a matrix runs EVERY entry on every dispatch (six
runners for six OSes); an input runs exactly the one you ask for. Dispatch six times to get six.

## Inputs

| input | meaning |
|---|---|
| `release` | the ghactrl release to download the agent from (e.g. `v0.1.0`) |
| `proxy-target` | optional local service to publish, e.g. `http://localhost:8080` |
| `max-seconds` | foreground cap (0 = none; the workflow's `timeout-minutes` still bounds it) |
| `detach` | `false` (default, foreground, portable) or `true` (background; POSIX `setsid` + a holding `sleep`) |

The **jobname, secret and server are read from the dispatch inputs**, not from `with:`. The action
refuses any non-dispatch event, or an empty jobname/secret/server, so a push or schedule can never open
a console.

## Driving it

```sh
ghactrl-cli dispatch --target console --job myjob --user agent-A --input os=windows-latest
ghactrl-cli operator --job myjob --exec "systeminfo"
ghactrl-cli operator --job myjob --setproxy http://localhost:8080

# the runner agent is an agentkit server, so a whole script (or env) works too:
ghactrl-cli run --job myjob --lang python3 --file ./check.py --env CI=1 --wait
```

The operator (with the server's key) drives the agent regardless of the runner's OS - Windows, macOS and
Linux agents all connect to the same server. The control channel is agentkit end-to-end; the relay only
pumps bytes, so scripts, files, env and interfaces need no relay change.
