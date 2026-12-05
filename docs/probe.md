# Seeing a RUNNING step live (the thing GitHub Actions can't do)

GitHub only shows a step's log after the step **ends**. With our system the runner's agent writes each
job's output to a file and serves it by byte offset, so the relay can expose it over HTTP **while the
job runs** — from curl, a dashboard, or another CI step.

## Endpoints (on the relay)

Open to the operator (the relay's operator key, when set):

| method | path | returns |
|---|---|---|
| GET | `/agents` | every online runner: `{jobname,label,who,email}` |
| GET | `/probe/jobs?jobname=J` | the runner's job list (id, state, exit, bytes) |
| GET | `/probe/job?jobname=J&id=I&since=N` | one job's `state`, `output` (from byte N), `output_bytes`, `exit` |
| GET | `/probe/follow?jobname=J&id=I` | **Server-Sent Events**: streams new output live, then `event: done` |

## Tail it like a log

```sh
# list jobs on a runner
curl -s -H "Authorization: Bearer $OPKEY" \
  https://relay.example.com/probe/jobs?jobname=myjob | jq .

# watch one job live (prints as it runs, ends when the job finishes)
curl -N -H "Authorization: Bearer $OPKEY" \
  "https://relay.example.com/probe/follow?jobname=myjob&id=j1"
```

Or poll `/probe/job` and advance `since` to the returned `output_bytes` — that's exactly what the
`--follow` stream does internally.

## Why this works when nothing else does

A probe attaches as an **extra operator** (operators are a set now, and the agent's frames are broadcast
to all of them), so **probing does not disturb** the orchestrator that is driving the job. The payload is
read over the agent's own file API, so it is the real, incremental output — not a GitHub step log.

## Caveats

- Output is per **job** (one command/task), not the raw step's whole log. The action's own boot messages
  still go to the GitHub log; what you stream here is what the agent runs.
- The relay is a dumb byte pump for the control channel; these probe endpoints are the relay acting as a
  short-lived operator, so they need the operator key and a live agent.
