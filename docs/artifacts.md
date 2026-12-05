# Moving files: the relay is for small things only

The control channel (operator ⇄ agent) runs through a relay / tunnel. That path is for **control
messages and small files** — logs, a config, a tiny result. Pushing large data through it is slow and,
on a cloudflared quick tunnel, unreliable. So the rule is by **size**, and every size has a proper home.

| size | how it moves | who does it | marker |
|---|---|---|---|
| **small** (≤ ~8 MiB; set `-max-relay-artifact`) | over the agent connection (relay/tunnel), streamed + sha256 | orch pulls it back itself | script prints `artifact: <path>` |
| **medium** (tens–hundreds MB) | **GitHub release asset** on the runner, pulled on the other side | the job uploads, the orchestrator pulls | script prints `uploaded: <release-url>` |
| **large** (GBs, images, buckets) | **OCI registry via ORAS** (ghcr.io/...), with concurrency + retry | the job pushes, the other side pulls | script prints `uploaded: <oci-ref>` |

## Why

- **The relay is a byte pump over a tunnel.** It is fine for control and small files; a multi-GB blob
  will be slow and can be cut by the tunnel. It also buffers on the agent.
- **A release asset** is served by GitHub's CDN, resumable, no tunnel involved. Good for "a build output
  I want to keep and download elsewhere".
- **ghcr / OCI (ORAS)** is a real registry: dedup, concurrency, retries, auth with the workflow token.
  Good for images and big arbitrary files. `oras push` uploads blobs in parallel.

## The hard cap

`orch` will **not** drag a big file through the relay. A job that prints `artifact: <bigfile>` gets it
**skipped** in the result (`ArtifactInfo.Skipped=true` with a note) if it exceeds `-max-relay-artifact`
(default 8 MiB). The job should instead push it and print `uploaded:`.

## From Python

```python
from gharunner import AsyncOrchestrator, Workspace

async with AsyncOrchestrator.from_env() as o:
    c = await o.spawn("ubuntu-latest"); await c.wait_ready()

    # small: produce it, declare with 'artifact:' -> comes back over the relay
    await c.run(shell="echo hi > out.txt && echo 'artifact: '$(pwd)/out.txt")

    # medium: push to a release on this runner; the caller (or another runner) pulls it
    await c.push_release("/work/build.zip", tag="ci-123")
    ...  # later, elsewhere:
    # await c2.pull_release("org/repo", "ci-123", "build.zip", "in/")

    # large: push to ghcr as an OCI artifact (concurrent, retried), pull on the other side
    await c.push_oci("/work/huge.tar", "ghcr.io/org/blob:sha256-x")
    await c2.pull_oci("ghcr.io/org/blob:sha256-x", "in/")
```

Login (on the runner) is the job's responsibility: `docker login ghcr.io -u USER -p $GITHUB_TOKEN`
(or `oras login ghcr.io ...`). The job needs `packages: write` (push) / `packages: read` (pull).
