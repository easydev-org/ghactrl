package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

// consoleWorkflow is the canonical console workflow, embedded so `install-workflow` can drop it into a
// repo without cloning anything. It must declare exactly the inputs `dispatch` sends: jobname, secret,
// server (and os / proxy-target optional). If you change the inputs, change both.
const consoleWorkflow = `name: console
on:
  workflow_dispatch:
    inputs:
      os:
        description: "the runner label (exactly one runner); defaults to ubuntu-latest"
        required: false
        type: string
        default: ubuntu-latest
      jobname:
        description: "console name (required)"
        required: true
        type: string
      secret:
        description: "one-time secret (minted by ghactrl-cli dispatch)"
        required: true
        type: string
      server:
        description: "wss://<relay>/ws"
        required: true
        type: string
      proxy-target:
        description: "optional local service to publish, e.g. http://localhost:8080"
        required: false
        type: string
permissions:
  contents: write
jobs:
  console:
    runs-on: ${{ inputs.os }}
    name: ${{ inputs.os }}
    timeout-minutes: 60
    steps:
      - uses: actions/checkout@v4
      - uses: easydev-org/ghactrl/action@main
        with:
          release: v0.0.8
          proxy-target: ${{ inputs.proxy-target }}
          max-seconds: "3300"
`

// cmdInstallWorkflow writes the console workflow into <repo>/.github/workflows/console.yml.
func cmdInstallWorkflow(args []string) {
	fs := flag.NewFlagSet("install-workflow", flag.ExitOnError)
	repoDir := fs.String("dir", ".", "the repository directory to write into")
	name := fs.String("name", "console.yml", "the workflow file name")
	force := fs.Bool("force", false, "overwrite an existing file")
	fs.Parse(args)
	dir := filepath.Join(*repoDir, ".github", "workflows")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "mkdir:", err)
		os.Exit(1)
	}
	out := filepath.Join(dir, *name)
	if _, err := os.Stat(out); err == nil && !*force {
		fmt.Fprintf(os.Stderr, "%s exists (use --force to overwrite)\n", out)
		os.Exit(1)
	}
	if err := os.WriteFile(out, []byte(consoleWorkflow), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "write:", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "wrote %s\n", out)
	fmt.Fprintf(os.Stderr, "next: commit+push it, then  ghactrl-cli target add <alias> --repo <org/repo> --workflow %s\n", *name)
}
