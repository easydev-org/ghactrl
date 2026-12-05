# Fan-out without matrix: one runner starts others, no permanent server

`ghactrl-orch` runs a **fan-out** inside a single GitHub Actions run, without a `matrix:` and without a
relay you have to deploy and keep running:

1. It starts the relay **in-process** on localhost.
2. It opens a **cloudflared quick tunnel** — a temporary public `https://*.trycloudflare.com` URL, no
   account and no domain — to expose that relay.
3. It asks GitHub to **dispatch one child run per target OS** (`workflow_dispatch` is one of the events a
   job's `GITHUB_TOKEN` may create, with `permissions: actions: write`). Each child is an ordinary
   GitHub runner, not a matrix leg.
4. It **polls `/agents` and drives each child the moment it appears** — never waiting for all of them. A
   child that cannot start (quota, queue, failure) is simply one that never appears; the rest are
   unaffected. Every child is independent.
5. It writes `orch-report.json`: per-child ready/exit/output.

## Why this is possible, and its limits

- A runner can start other runners only **through GitHub's API** (runners are GitHub-provisioned).
  `workflow_dispatch` / `repository_dispatch` are the two events a job's `GITHUB_TOKEN` may create.
- The children are in **separate VMs behind NAT**, so they cannot reach the orchestrator's `localhost`.
  That is what the quick tunnel is for: it makes the orchestrator's temporary relay publicly reachable.
- Quick tunnels are **temporary and rate-limited** (Cloudflare may answer `429` if many are opened
  quickly; the orchestrator retries). Fine for CI fan-out; use a named tunnel on your own domain for
  anything long-lived.
- **Flat fan-out only.** GitHub limits chained `GITHUB_TOKEN`-triggered runs; 1 orchestrator -> N
  children is safe, deeper trees are not.
- Each child consumes a **concurrency slot** of your account.

## Files

- `internal/relay` — the relay, importable (so the orchestrator embeds it).
- `cmd/orch` — the orchestrator.
- `.github/workflows/orch-fanout.yml` — the orchestrator job (`permissions: actions: write`).
- `.github/workflows/console-child.yml` — the child (console action + `label` + `max-runtime`).

## Run it

```sh
gh workflow run orch-fanout.yml -f targets=ubuntu-latest,windows-latest -f command='uname -a || ver'
```

The orchestrator prints `ORCH_TUNNEL=wss://...` and a JSON report; the report is uploaded as an artifact.

## The independent-drive contract (the important part)

`driveChild` waits, up to `-ready-wait`, for exactly one child to show up in `/agents`, then runs the
command on it and records the result. Children are driven in parallel goroutines, each with its own
deadline. **No child's readiness depends on any other child.** A job that never starts, or starts late,
does not stall or fail the ones that did. This is exactly what `matrix:` cannot express: matrix is a
fixed set decided at submission; here the set is decided at runtime and each member is handled on its
own schedule.
