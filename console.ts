// ghactrl CONSOLE — an easy-action-engine plan that IS the console runner. It replaces console-one.yml,
// console-child.yml and verify-console.yml (all of which: download ghactrl-agent, run it in the FOREGROUND
// so an outside operator can drive it).
//
// The agent is a long-lived foreground process → `run.resident` (the step IS the console; it blocks the
// whole job, optionally publishing a local service via -proxy). jobname/secret/server come from the
// dispatch env (exported by the workflow), never hardcoded, never on push. Runs on any runner label.
import { plan, core, run, runPlan } from "easy-action-engine";

const RELEASE = process.env.GHACTRL_RELEASE || "v0.2.0";
const REPO = process.env.GHACTRL_REPO || "easydev-org/ghactrl";
const MAX_SECONDS = Number(process.env.CONSOLE_MAX_SECONDS || "3300");
const osLabel = process.env.CONSOLE_OS || "ubuntu-26.04";
const proxy = process.env.CONSOLE_PROXY || "";

// Download the agent binary for THIS runner into ./ghactrl-agent[.exe] (same asset logic as the old action).
const FETCH = `set -euo pipefail
echo "job=$CONSOLE_JOBNAME server=$CONSOLE_SERVER"
[ -n "$CONSOLE_JOBNAME" ] && [ -n "$CONSOLE_SECRET" ] && [ -n "$CONSOLE_SERVER" ] || { echo "::error::missing jobname/secret/server"; exit 2; }
os="$(echo "\${RUNNER_OS:-Linux}" | tr '[:upper:]' '[:lower:]')"; [ "$os" = macos ] && os=darwin
case "\${RUNNER_ARCH:-X64}" in X64) arch=amd64;; ARM64) arch=arm64;; ARM) arch=arm;; *) arch=amd64;; esac
ext=""; [ "$os" = windows ] && ext=".exe"
url="https://github.com/${REPO}/releases/download/${RELEASE}/ghactrl-agent-$os-$arch$ext"
echo "downloading $url"
curl -fsSL --retry 3 -o "ghactrl-agent$ext" "$url"
[ "$os" = windows ] || chmod +x "ghactrl-agent$ext"
ls -l ghactrl-agent*`;

// The foreground agent command (run.resident wraps the whole process group in a timeout).
const AGENT = `bin=./ghactrl-agent; [ "\${RUNNER_OS:-Linux}" = Windows ] && bin=./ghactrl-agent.exe
"$bin" -server "$CONSOLE_SERVER" -job "$CONSOLE_JOBNAME" -secret "$CONSOLE_SECRET" \\
  -inst "\${GITHUB_RUN_ID:-run}-\${GITHUB_RUN_ATTEMPT:-1}" \\
  \${CONSOLE_LABEL:+-label "$CONSOLE_LABEL"} \\
  \${CONSOLE_PROXY:+-proxy "$CONSOLE_PROXY"} \\
  \${CONSOLE_MAX_RUNTIME:+-max-runtime "\${CONSOLE_MAX_RUNTIME}s"}`;

function portOf(url: string): number | undefined {
  try {
    return Number(new URL(url).port) || undefined;
  } catch {
    return undefined;
  }
}

const p = plan("ghactrl-console")
  .guest("console", osLabel)
    .build()
      .step(core.sh({ run: FETCH }))
      .step(run.resident({
        run: AGENT,
        maxSeconds: MAX_SECONDS,
        ...(proxy ? { port: portOf(proxy) } : {}),
      }))
  .preset("all", ["console"]);

export default p;

await runPlan(p, { local: process.env.EAE_LOCAL === "1" });
