// ghactrl FAN-OUT — an easy-action-engine plan for orchestration that runs INSIDE one workflow, no matrix,
// no standing relay. Replaces orch-fanout.yml and run-script.yml (same mechanism: build ghactrl-orch, then
// run it in the foreground — it starts a relay + quick tunnel, dispatches one child per target OS, drives
// each, and writes orch-report.json).
//
// This plan runs on the orchestrator runner (EAE_LOCAL=1). The dispatch command differs by caller:
//   orch-fanout  : TARGETS + COMMAND
//   run-script   : TARGETS + SCRIPT_B64 + LANG
// Both are read from env and forwarded to ghactrl-orch.
import { plan, core, runPlan } from "easy-action-engine";

const TARGETS = process.env.TARGETS || "ubuntu-26.04";
const COMMAND = process.env.COMMAND || "";
const SCRIPT_B64 = process.env.SCRIPT_B64 || "";
const LANG = process.env.LANG_ || process.env.SCRIPT_LANG || "python3";

// install cloudflared (quick-tunnel binary).
const CLOUDFLARED = `set -euo pipefail
curl -fsSL -o /tmp/cloudflared https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-amd64
chmod +x /tmp/cloudflared
/tmp/cloudflared --version`;

// build the orchestrator (linux amd64 — the orchestrator always runs on Linux).
const BUILD = `set -euo pipefail
CGO_ENABLED=0 go build -o /tmp/ghactrl-orch ./cmd/orch`;

// decode an optional script (run-script mode), then run the orchestrator in the FOREGROUND. It is a
// one-shot fan-out (runs to completion), so a plain shell step is right — the children it dispatches are
// the long-lived part and live in their own runs.
const RUN = `set -euo pipefail
args=( -repo "$GITHUB_REPOSITORY" -workflow console-child.yml -ref "$GITHUB_REF_NAME" -cloudflared /tmp/cloudflared )
if [ -n "\${SCRIPT_B64:-}" ]; then
  case "\${LANG_:-python3}" in python*|python3) ext=py;; node|javascript|js) ext=mjs;; bash|sh) ext=sh;; pwsh|powershell) ext=ps1;; *) ext=txt;; esac
  mkdir -p "$RUNNER_TEMP/job"; printf '%s' "$SCRIPT_B64" | base64 -d > "$RUNNER_TEMP/job/main.$ext"
  args+=( -script-file "$RUNNER_TEMP/job/main.$ext" -script-lang "\${LANG_:-python3}" )
else
  args+=( -command "\${COMMAND:-uname -a}" )
fi
IFS=',' read -ra ts <<< "\${TARGETS:-ubuntu-26.04}"
for t in "\${ts[@]}"; do args+=( -target "$(echo "$t" | xargs)" ); done
/tmp/ghactrl-orch "\${args[@]}" | tee /tmp/orch.out
cat orch-report.json 2>/dev/null || true`;

const p = plan("ghactrl-orch")
  .guest("orchestrate", "ubuntu-26.04")
    .build()
      .step(core.sh({ run: CLOUDFLARED }))
      .step(core.sh({ run: BUILD }))
      .step(core.sh({ run: RUN }))
  .preset("all", ["orchestrate"]);

export default p;

await runPlan(p, { local: process.env.EAE_LOCAL === "1" });
void TARGETS;
void COMMAND;
void SCRIPT_B64;
void LANG;
