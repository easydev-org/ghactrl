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
// No need to ship the whole ghactrl tree to each child: the factory's console-child already checks ghactrl
// out (FIND_SRC cds into ./ghactrl). Uploading the full repo over the relay is slow and times out.
if (!process.env.EAE_LOCAL) process.env.EAE_NO_UPLOAD ??= "1";

// Locate the ghactrl source root (the dir containing go.mod + cmd/). On the e2e runner the plan runs from
// the caller checkout (cwd); on an orchd CHILD the factory checks ghactrl out under ./ghactrl, and the
// agent's cwd is the factory workspace — so search a few candidates instead of assuming cwd.
const FIND_SRC = `src="."
for c in "$PWD" "$PWD/ghactrl" "$PWD/../ghactrl" "." "./ghactrl"; do
  if [ -f "$c/go.mod" ] && [ -d "$c/cmd/server" ]; then src="$c"; break; fi
done
echo "ghactrl source: $src"
cd "$src"`;

// Build the three binaries AND run the e2e driver in ONE shell so `cd "$src"` persists across both — two
// separate steps each start a fresh shell and could pick different `src` dirs (the bug that made the driver
// look in a bin/ that the build never wrote to). GHACTRL_BIN is the ABSOLUTE dir the build used.
const BUILD_AND_E2E = [
  "set -euo pipefail",
  FIND_SRC,
  'src="$PWD"',
  'ext=""; [ "$(go env GOOS)" = windows ] && ext=".exe"',
  "mkdir -p bin",
  'for b in server agent cli; do CGO_ENABLED=0 go build -o "bin/ghactrl-$b$ext" "./cmd/$b"; done',
  "ls -l bin",
  'go build -o "bin/drive$ext" ./e2e/drive',
  'GHACTRL_BIN="$src/bin" "./bin/drive$ext"',
].join("\n");

const p = plan("ghactrl")

  // e2e: build + run the cross-platform driver on the current Linux runner.
  .guest("e2e", "ubuntu-26.04")
    .build()
      .step(core.sh({ run: BUILD_AND_E2E }))

  // e2e-all: one guest per hosted runner family; each guest runs the SAME build+driver ON ITS OWN runner.
  // Under orchd these become independent children (different `runs-on` labels); locally `e2e-all` isn't run.
  .guest("e2e-ubuntu-amd64", "ubuntu-26.04").build()
    .step(core.sh({ run: BUILD_AND_E2E }))
  .guest("e2e-ubuntu-arm64", "ubuntu-26.04-arm").build()
    .step(core.sh({ run: BUILD_AND_E2E }))
  .guest("e2e-windows-amd64", "windows-latest").build()
    .step(core.sh({ run: BUILD_AND_E2E }))
  .guest("e2e-windows-arm64", "windows-11-arm").build()
    .step(core.sh({ run: BUILD_AND_E2E }))
  .guest("e2e-macos-arm64", "macos-latest").build()
    .step(core.sh({ run: BUILD_AND_E2E }))
  .guest("e2e-macos-intel", "macos-26-intel").build()
    .step(core.sh({ run: BUILD_AND_E2E }))

  .preset("e2e", ["e2e"])
  .preset("e2e-all", ["e2e-ubuntu-amd64", "e2e-ubuntu-arm64", "e2e-windows-amd64", "e2e-windows-arm64", "e2e-macos-arm64", "e2e-macos-intel"]);

export default p;

// Run here under a plain job (EAE_LOCAL=1); drive children under orchd (GHA_CONTROL); no-op otherwise.
await runPlan(p, { local: process.env.EAE_LOCAL === "1" });
