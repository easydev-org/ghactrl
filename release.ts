// ghactrl RELEASE — an easy-action-engine plan: on a `vX.Y.Z` tag, build every platform binary with the
// Makefile and attach them to a GitHub Release. Replaces release.yml.
//
// The release assets (ghactrl-agent-<os>-<arch>, ghactrl-orchd-linux-amd64, …) are what orchestrate.yml /
// console download instead of compiling from source on every CI run.
import { plan, core, github, runPlan } from "easy-action-engine";

const TAG = process.env.RELEASE_TAG || process.env.GITHUB_REF_NAME || "";

const p = plan("ghactrl-release")
  .guest("release", "ubuntu-26.04")
    .build()
      .step(core.sh({ run: "make build OUT=dist" }))
      .step(core.sh({ run: "ls -l dist" }))
      .step(core.sh({
        // github.release upload needs the release to already exist — create it (idempotent) first.
        run: [
          "set -euo pipefail",
          '[ -n "$RELEASE_TAG" ] || { echo "::error::no RELEASE_TAG"; exit 2; }',
          'gh release view "$RELEASE_TAG" >/dev/null 2>&1 || gh release create "$RELEASE_TAG" --title "$RELEASE_TAG" --notes "automated release"',
        ].join("\n"),
      }))
      .step(github.release({ action: "upload", tag: TAG, files: ["dist/*"], tokenEnv: "GH_TOKEN" }))
  .preset("all", ["release"]);

export default p;

await runPlan(p, { local: process.env.EAE_LOCAL === "1" });
