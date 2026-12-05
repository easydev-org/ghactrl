#!/usr/bin/env python3
"""Example of a business-repo CI script, run on every target runner by the runners repo.

This is ordinary Python. It runs INSIDE a child runner (started by the runners repo), with that
runner's OS, toolchain and checkout of THIS repo - because the child runs here, in the caller's
context, once it is dispatched.

Nothing here knows about relays, secrets, tunnels or fan-out: the runners repo owns all of that. The
script's exit code is the job's result.
"""
import os
import platform
import subprocess
import sys


def main() -> int:
    print("=" * 60)
    print("hello from a business-repo script")
    print("python      :", sys.version.split()[0])
    print("platform    :", platform.platform())
    print("machine     :", platform.machine())
    print("cwd         :", os.getcwd())
    print("GITHUB_REPO :", os.environ.get("GITHUB_REPOSITORY", "?"))
    print("=" * 60)

    # Do the actual CI work here. A trivial example: the interpreter's version must be recent.
    major = sys.version_info.major
    if major < 3:
        print("ERROR: need Python 3", file=sys.stderr)
        return 1

    # You can shell out to the project's tools; they are installed on this runner.
    for tool in ("git", "make"):
        try:
            out = subprocess.run([tool, "--version"], capture_output=True, text=True).stdout.strip()
            print(f"{tool:6}: {out}")
        except FileNotFoundError:
            print(f"{tool:6}: not present on this runner (fine)")

    print("script OK")
    return 0


if __name__ == "__main__":
    sys.exit(main())
