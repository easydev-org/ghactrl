package main

// sandbox / ps — the "lingering runner" interface.
//
// A SANDBOX is not a separate subsystem: it is an ORDINARY ghactrl console runner (a job that checks
// out + runs the ghactrl action) that we KEEP ALIVE and mark `idle` in the relay registry, so it shows
// up in `ps` as a runner with no task running that you can drive at any time with the ordinary
// `run`/`task` commands — NO attach needed (every command dials the agent on its own).
//
//   ghactrl-cli sandbox --os linux/amd64        # dispatch one lingering runner, print its jobname
//   ghactrl-cli run --job <jobname> --line "…"  # drive it (existing command)
//   ghactrl-cli ps                                # every connected runner + its state
//
// `ps` shows the relay registry state machine per connected runner:
//   running  an agent is attached (a task may be running)
//   idle     an agent is attached but NO task is running — a sandbox, or a debug=true failure held
//            for inspection
// (a disconnected runner simply disappears: "stopped" is its absence.)

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/easydev-org/ghactrl/internal/config"
)

// osLabel maps a friendly "os/arch" to a GitHub-hosted runner label. Unknown forms pass through
// verbatim (so a self-hosted label like "gpu-box" works unchanged).
func osLabel(friendly string) string {
	switch strings.ToLower(strings.TrimSpace(friendly)) {
	case "", "linux", "linux/amd64", "ubuntu", "ubuntu/amd64":
		return "ubuntu-latest"
	case "linux/arm64", "ubuntu/arm64":
		return "ubuntu-24.04-arm"
	case "windows", "windows/amd64", "win":
		return "windows-latest"
	case "windows/arm64":
		return "windows-11-arm"
	case "macos", "macos/arm64", "mac", "osx":
		return "macos-latest"
	case "macos/amd64", "macos/intel":
		return "macos-13"
	}
	return friendly
}

func isJobnameChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-'
}

func newJobname(prefix, osName string) string {
	// jobname later becomes the proxy subdomain, so keep it DNS-safe: [a-z0-9-].
	base := strings.ToLower(prefix + "-" + strings.ReplaceAll(osName, "/", "-"))
	base = strings.Map(func(r rune) rune {
		if isJobnameChar(r) {
			return r
		}
		return '-'
	}, base)
	return fmt.Sprintf("%s-%d", strings.Trim(base, "-"), time.Now().Unix())
}

// dispatchRunner mints a secret, dispatches the console workflow on the chosen runner label, and returns
// the jobname (the relay address is set on the job by the workflow via `server`). It mirrors cmdDispatch.
func dispatchRunner(cfg *config.Config, srv, tok, repo, workflow, ref, label, jobname, user string,
	extra map[string]string) error {
	var sec struct {
		Secret  string `json:"secret"`
		Expires int64  `json:"expires"`
	}
	if err := doJSON("POST", httpBase(srv)+"/secret", operatorKey(),
		map[string]string{"jobname": jobname, "user": user}, &sec); err != nil {
		return fmt.Errorf("secret: %w", err)
	}
	var info struct {
		Addr string `json:"addr"`
	}
	if err := doJSON("GET", httpBase(srv)+"/info", "", nil, &info); err != nil {
		return fmt.Errorf("info: %w", err)
	}
	if info.Addr == "" {
		return fmt.Errorf("server /info returned an empty addr; set GHACTRL_ADDR on the server")
	}
	inputs := map[string]string{"jobname": jobname, "secret": sec.Secret, "server": info.Addr}
	if label != "" {
		inputs["os"] = label
	}
	for k, v := range extra {
		inputs[k] = v
	}
	return ghDispatch(tok, repo, workflow, ref, inputs)
}

func cmdSandbox(cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("sandbox", flag.ExitOnError)
	server := fs.String("server", "", "server base (overrides config)")
	osArg := fs.String("os", "linux/amd64", "os/arch or runner label: linux/amd64, linux/arm64, windows/amd64, macos/arm64, or a self-hosted label")
	targetName := fs.String("target", "", "a saved target (repo+workflow) to dispatch the sandbox runner from")
	repo := fs.String("repo", "", "org/repo (overrides target)")
	workflow := fs.String("workflow", "", "workflow file (overrides target)")
	ref := fs.String("ref", "", "git ref (overrides target)")
	token := fs.String("token", "", "GitHub token (overrides config)")
	user := fs.String("user", "", "registered display name")
	jobname := fs.String("job", "", "explicit jobname (default: auto)")
	wait := fs.Duration("wait", 8*time.Minute, "how long to wait for the agent to come online")
	runtime := fs.String("runtime", "7200", "max-runtime seconds for the sandbox runner (console-child input)")
	fs.Parse(args)

	srv := pick(*server, cfg.Server)
	tok := pick(*token, cfg.GitHubToken)
	rp, wf, rf := *repo, *workflow, *ref
	if *targetName != "" {
		t, ok := cfg.Targets[*targetName]
		if !ok {
			fmt.Fprintf(os.Stderr, "no such target %q\n", *targetName)
			os.Exit(2)
		}
		rp, wf, rf = pick(*repo, t.Repo), pick(*workflow, t.Workflow), pick(*ref, t.Ref)
	}
	if rf == "" {
		rf = "main"
	}
	u := pick(*user, cfg.Name)
	require("server", srv)
	require("github token", tok)
	require("user (--user or config name)", u)
	require("repo (--repo or --target)", rp)
	require("workflow (--workflow or --target)", wf)

	label := osLabel(*osArg)
	job := *jobname
	if job == "" {
		job = newJobname("sbx", *osArg)
	}
	fmt.Fprintf(os.Stderr, "sandbox: dispatching %s on %q as job %q\n", rp, label, job)
	if err := dispatchRunner(cfg, srv, tok, rp, wf, rf, label, job, u, map[string]string{"max-runtime": *runtime}); err != nil {
		fmt.Fprintln(os.Stderr, "dispatch:", err)
		os.Exit(1)
	}

	// Wait for the agent to appear in the registry, then mark it idle (a sandbox has no task running).
	fmt.Fprintf(os.Stderr, "sandbox: waiting up to %s for the agent…\n", *wait)
	deadline := time.Now().Add(*wait)
	for {
		var out struct {
			Agents []struct {
				Jobname string `json:"jobname"`
			} `json:"agents"`
		}
		if err := doJSON("GET", httpBase(srv)+"/agents?key="+operatorKey(), "", nil, &out); err == nil {
			for _, a := range out.Agents {
				if a.Jobname == job {
					_ = doJSON("POST", httpBase(srv)+"/state", operatorKey(),
						map[string]string{"jobname": job, "state": "idle"}, nil)
					fmt.Println(job) // stdout = the jobname, so `j=$(ghactrl-cli sandbox …)`
					fmt.Fprintf(os.Stderr, "sandbox ready (idle). drive it:  ghactrl-cli run --job %s --line \"…\"\n", job)
					return
				}
			}
		}
		if time.Now().After(deadline) {
			fmt.Fprintf(os.Stderr, "sandbox: agent for %q did not come online within %s (the run may be queued; check GitHub Actions)\n", job, *wait)
			fmt.Println(job)
			os.Exit(3)
		}
		time.Sleep(3 * time.Second)
	}
}

func cmdPs(cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("ps", flag.ExitOnError)
	server := fs.String("server", "", "server base (overrides config)")
	fs.Parse(args)
	srv := pick(*server, cfg.Server)
	require("server", srv)
	var out struct {
		Agents []struct {
			Jobname string `json:"jobname"`
			Label   string `json:"label"`
			State   string `json:"state"`
			Who     string `json:"who"`
		} `json:"agents"`
	}
	if err := doJSON("GET", httpBase(srv)+"/agents?key="+operatorKey(), "", nil, &out); err != nil {
		fmt.Fprintln(os.Stderr, "ps:", err)
		os.Exit(1)
	}
	if len(out.Agents) == 0 {
		fmt.Println("(no runners online)")
		return
	}
	fmt.Printf("%-28s %-10s %-16s %s\n", "JOBNAME", "STATE", "RUNNER", "USER")
	for _, a := range out.Agents {
		st := a.State
		if st == "" {
			st = "running"
		}
		fmt.Printf("%-28s %-10s %-16s %s\n", a.Jobname, st, a.Label, a.Who)
	}
}

// ghDispatch calls GitHub's workflow_dispatch REST API. 204 = accepted.
func ghDispatch(tok, repo, workflow, ref string, inputs map[string]string) error {
	body, _ := json.Marshal(map[string]any{"ref": ref, "inputs": inputs})
	u := fmt.Sprintf("https://api.github.com/repos/%s/actions/workflows/%s/dispatches", repo, workflow)
	req, _ := http.NewRequest("POST", u, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 204 {
		var buf bytes.Buffer
		buf.ReadFrom(resp.Body)
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(buf.String()))
	}
	return nil
}
