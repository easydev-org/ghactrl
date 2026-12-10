// ghactrl's CI, as easy-action-engine plans. Each workflow that is really "CI" calls one preset here.
//
//   e2e        — build the 3 binaries + run the Go cross-platform e2e driver on THIS runner (was e2e.yml)
//   e2e-all     — the same e2e driver on every hosted runner family (was e2e-all-runners.yml): a plan of
//                 one guest per OS, each run by its own runner via orchd children (one guest = one runner).
//
// `runPlan({local})` runs the selected preset HERE (EAE_LOCAL=1, a plain runs-on: job).
// `runIfOrchestrated` (via runPlan when GHA_CONTROL set) fans the guests out to child runners.
import { plan, core, runPlan } from "easy-action-engine";

// Cap concurrent child runners for the fan-out (6-OS e2e-all): draining in waves avoids the runner-quota
// stampede where queued children never become ready ('fetch failed'). Overridable by the real env.
process.env.EAE_MAX_RUNNERS ??= process.env.EAE_LOCAL ? "0" : "2";

// Locate the ghactrl source root (the dir containing go.mod + cmd/). On the e2e runner the plan runs from
// the caller checkout (cwd); on an orchd CHILD the factory checks ghactrl out under ./ghactrl, and the
// agent's cwd is the factory workspace — so search a few candidates instead of assuming cwd.
const FIND_SRC = `src="."
for c in "$PWD" "$PWD/ghactrl" "$PWD/../ghactrl" "." "./ghactrl"; do
  if [ -f "$c/go.mod" ] && [ -d "$c/cmd/server" ]; then src="$c"; break; fi
done
echo "ghactrl source: $src"
cd "$src"`;

// A shell snippet that builds the three binaries for THIS runner into ./bin (used by the e2e driver).
const BUILD_THREE = [
  "set -euo pipefail",
  FIND_SRC,
  'ext=""; [ "$(go env GOOS)" = windows ] && ext=".exe"',
  "mkdir -p bin",
  'for b in server agent cli; do CGO_ENABLED=0 go build -o "bin/ghactrl-$b$ext" "./cmd/$b"; done',
  "ls -l bin",
].join("\n");

// Runs the Go e2e driver on THIS runner (builds driver, executes it). Proves the whole loop locally.
const RUN_DRIVER = [
  "set -euo pipefail",
  FIND_SRC,
  'ext=""; [ "$(go env GOOS)" = windows ] && ext=".exe"',
  'go build -o "bin/drive$ext" ./e2e/drive',
  'GHACTRL_BIN="$PWD/bin" "bin/drive$ext"',
].join("\n");

const p = plan("ghactrl")

  // e2e: build + run the cross-platform driver on the current Linux runner.
  .guest("e2e", "ubuntu-26.04")
    .build()
      .step(core.sh({ run: BUILD_THREE }))
      .step(core.sh({ run: RUN_DRIVER }))

  // e2e-all: one guest per hosted runner family; each guest runs the SAME build+driver ON ITS OWN runner.
  // Under orchd these become independent children (different `runs-on` labels); locally `e2e-all` isn't run.
  .guest("e2e-ubuntu-amd64", "ubuntu-26.04").build()
    .step(core.sh({ run: BUILD_THREE })).step(core.sh({ run: RUN_DRIVER }))
  .guest("e2e-ubuntu-arm64", "ubuntu-26.04-arm").build()
    .step(core.sh({ run: BUILD_THREE })).step(core.sh({ run: RUN_DRIVER }))
  .guest("e2e-windows-amd64", "windows-latest").build()
    .step(core.sh({ run: BUILD_THREE })).step(core.sh({ run: RUN_DRIVER }))
  .guest("e2e-windows-arm64", "windows-11-arm").build()
    .step(core.sh({ run: BUILD_THREE })).step(core.sh({ run: RUN_DRIVER }))
  .guest("e2e-macos-arm64", "macos-latest").build()
    .step(core.sh({ run: BUILD_THREE })).step(core.sh({ run: RUN_DRIVER }))
  .guest("e2e-macos-intel", "macos-26-intel").build()
    .step(core.sh({ run: BUILD_THREE })).step(core.sh({ run: RUN_DRIVER }))

  .preset("e2e", ["e2e"])
  .preset("e2e-all", ["e2e-ubuntu-amd64", "e2e-ubuntu-arm64", "e2e-windows-amd64", "e2e-windows-arm64", "e2e-macos-arm64", "e2e-macos-intel"]);

export default p;

// Run here under a plain job (EAE_LOCAL=1); drive children under orchd (GHA_CONTROL); no-op otherwise.
await runPlan(p, { local: process.env.EAE_LOCAL === "1" });
