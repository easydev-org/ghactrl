// Command ghactrl-orch runs a FAN-OUT inside one GitHub Actions run, without matrix and without a
// permanently deployed relay:
//
//  1. it starts the relay in-process on localhost;
//  2. it starts a cloudflared QUICK TUNNEL (no account, no domain) to expose that relay at a public
//     wss:// URL;
//  3. it asks GitHub to dispatch N child runs (one per target OS), each with a distinct jobname and
//     the tunnel URL — the children are ordinary GitHub runners, NOT matrix legs;
//  4. it POLLS /agents and drives EACH CHILD THE MOMENT IT APPEARS. It never waits for all of them:
//     a child that cannot start (quota, queue, failure) is simply one that never appears, and the run
//     still completes the children that did. Every child is independent.
//  5. it writes a JSON report: per-child status and the output of the command it ran there.
//
// This is possible because workflow_dispatch is one of the events a job's GITHUB_TOKEN may create
// (with `permissions: actions: write`), so a runner can start other runners via the API.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/easydev-org/agentkit/client"
	"github.com/easydev-org/agentkit/ws"

	"github.com/easydev-org/ghactrl/internal/relay"
)

type targetSpec struct {
	Label string // e.g. "ubuntu-latest"; also the child's `os` dispatch input
}

// jobSpec is what to run on a child: either a shell line, or a whole script in a language.
type jobSpec struct {
	shell  string
	script string
	lang   string
}

// child is one dispatched runner. It is driven independently: ready becomes true when its agent shows
// up in /agents; if it never does, it simply ends with an error and the others are unaffected.
type child struct {
	name      string
	target    string
	runID     int64 // the GitHub run id of this child (for cancel)
	ready     bool
	started   time.Time
	out       []string
	exit      int
	err       error
	artifacts []string // local paths where downloaded artifacts were saved
	results   []string // lines the script emitted as "RESULT: ..." (explicit completion output)
	stages    []string // lines "stage: <name>" the script emitted (for staged work)
}

func main() {
	var (
		repo       = flag.String("repo", os.Getenv("GITHUB_REPOSITORY"), "org/repo to dispatch (default GITHUB_REPOSITORY)")
		workflow   = flag.String("workflow", "console-one.yml", "workflow file with the console action")
		ref        = flag.String("ref", "main", "git ref to run")
		token      = flag.String("token", os.Getenv("GITHUB_TOKEN"), "token with actions:write (default GITHUB_TOKEN)")
		user       = flag.String("user", "agent-A", "registered display name for the children")
		command    = flag.String("command", "uname -a; echo hello from $GHACTRL_CHILD", "shell command to run on each child (ignored if -script-file is set)")
		scriptFile = flag.String("script-file", "", "a SCRIPT to run on each child (its contents are sent; the child needs no checkout of the caller repo)")
		scriptLang = flag.String("script-lang", "python3", "interpreter for -script-file (python3, node, bash, ...)")
		opKey      = flag.String("opkey", "", "relay operator key (default: random, generated here)")
		cfd        = flag.String("cloudflared", "cloudflared", "path to the cloudflared binary")
		settle     = flag.Duration("settle", 3*time.Minute, "how long to keep accepting children before finishing")
		readyWait  = flag.Duration("ready-wait", 4*time.Minute, "max time to wait for any one child to appear")
		report     = flag.String("report", "orch-report.json", "where to write the JSON report")
		childMax   = flag.Int("child-max-runtime", 300, "each child self-exits after this many seconds")
		collectDir = flag.String("collect-dir", "artifacts", "where to save files the children produce (pulled over the agent)")
	)
	var targets stringSlice
	flag.Var(&targets, "target", "a child runner label (repeatable), e.g. -target ubuntu-latest -target windows-latest")
	flag.Parse()

	if *repo == "" {
		log.Fatal("need -repo (or GITHUB_REPOSITORY)")
	}
	if *token == "" {
		log.Fatal("need -token (or GITHUB_TOKEN with actions:write)")
	}
	if len(targets) == 0 {
		targets = []string{"ubuntu-latest"}
	}
	if *opKey == "" {
		*opKey = randomKey()
	}

	// 1. relay, in-process.
	port := freePort()
	rl := relay.New(relay.Config{OperatorKey: *opKey, Addr: ""}) // Addr filled after the tunnel URL is known
	srv := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", port), Handler: rl.Handler()}
	go srv.ListenAndServe()
	defer srv.Close()
	if err := waitHTTP(fmt.Sprintf("http://127.0.0.1:%d/healthz", port), 10*time.Second); err != nil {
		log.Fatalf("relay did not start: %v", err)
	}
	log.Printf("relay listening on 127.0.0.1:%d", port)

	// 2. quick tunnel.
	tunnelURL, stopCFD, err := startQuickTunnelRetry(*cfd, port, 5, 10*time.Second)
	if err != nil {
		log.Fatalf("quick tunnel: %v", err)
	}
	defer stopCFD()
	wsURL := strings.Replace(tunnelURL, "https://", "wss://", 1) + "/ws"
	rl.SetAddr(wsURL)
	log.Printf("quick tunnel up: %s", wsURL)
	fmt.Printf("ORCH_TUNNEL=%s\n", wsURL)

	// 3. dispatch one child per target.
	var children []*child
	orch := &orchClient{base: fmt.Sprintf("http://127.0.0.1:%d", port), key: *opKey}
	for i, t := range targets {
		name := fmt.Sprintf("orch-%d-%d", time.Now().Unix(), i)
		secret, infoAddr, err := orch.mintSecret(name, *user)
		if err != nil {
			log.Printf("child %s: mint secret: %v", name, err)
			continue
		}
		inputs := map[string]string{"jobname": name, "secret": secret, "server": infoAddr, "os": t,
			"max-runtime": fmt.Sprintf("%d", *childMax)}
		runID, err := ghDispatch(*token, *repo, *workflow, *ref, inputs)
		if err != nil {
			log.Printf("child %s (%s): dispatch failed: %v", name, t, err)
			continue
		}
		log.Printf("child %s dispatched for %s (run %d)", name, t, runID)
		children = append(children, &child{name: name, target: t, runID: runID})
	}

	// Control API: a Python orchestration script (or a human) can cancel one child's runner by jobname
	// with  POST http://<ctrl>/cancel?jobname=<name>  before it finishes. Backed by run ids.
	ctrlPort := freePort()
	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/cancel", func(w http.ResponseWriter, req *http.Request) {
			name := req.URL.Query().Get("jobname")
			for _, c := range children {
				if c.name == name {
					if err := cancelRun(*token, *repo, c.runID); err != nil {
						http.Error(w, err.Error(), 500)
						return
					}
					fmt.Fprintf(w, "cancelled %s (run %d)\n", name, c.runID)
					return
				}
			}
			http.Error(w, "no such child", 404)
		})
		http.ListenAndServe(fmt.Sprintf("127.0.0.1:%d", ctrlPort), mux)
	}()
	fmt.Printf("ORCH_CONTROL=http://127.0.0.1:%d/cancel\n", ctrlPort)

	// 4. drive each child INDEPENDENTLY the moment it appears. No wait-for-all.
	ctx, cancel := context.WithTimeout(context.Background(), *settle+*readyWait)
	defer cancel()

	spec := jobSpec{shell: *command}
	if *scriptFile != "" {
		b, err := os.ReadFile(*scriptFile)
		if err != nil {
			log.Fatalf("read script: %v", err)
		}
		spec = jobSpec{script: string(b), lang: *scriptLang}
	}

	var wg sync.WaitGroup
	for _, c := range children {
		wg.Add(1)
		go func(c *child) {
			defer wg.Done()
			driveChild(ctx, orch, c.name, c.target, spec, *readyWait, *collectDir, c)
			// C: the runner has finished its work (and its artifact, if any, is collected). Cancel its
			// GitHub run so the runner is released NOW instead of waiting for max-runtime.
			if c.ready && c.runID != 0 {
				if err := cancelRun(*token, *repo, c.runID); err != nil {
					log.Printf("child %s: cancel run %d: %v", c.name, c.runID, err)
				} else {
					log.Printf("child %s: cancelled run %d (runner released)", c.name, c.runID)
				}
			}
		}(c)
	}
	wg.Wait()

	// 5. report.
	var rows []reportRow
	ok := 0
	for _, c := range children {
		row := reportRow{Jobname: c.name, Target: c.target, Ready: c.ready, Exit: c.exit, Output: c.out,
			Results: c.results, Stages: c.stages}
		for _, local := range c.artifacts {
			row.Artifacts = append(row.Artifacts, artifactInfo{
				Remote: filepath.Base(local), Local: local, Bytes: fileSize(local), Sha256: sha256File(local)})
		}
		if c.err != nil {
			row.Error = c.err.Error()
		}
		if c.ready && c.exit == 0 {
			ok++
		}
		rows = append(rows, row)
	}
	b, _ := json.MarshalIndent(map[string]any{
		"tunnel": wsURL, "children": rows, "dispatched": len(children), "succeeded": ok,
	}, "", "  ")
	_ = os.WriteFile(*report, b, 0o644)
	fmt.Println(string(b))
	log.Printf("done: %d/%d children succeeded (dispatched %d, report %s)", ok, len(targets), len(children), *report)
	if ok == 0 {
		os.Exit(1)
	}
}

// driveChild waits (up to readyWait) for ONE child's agent to appear in /agents, then runs the command
// on it and keeps the result. It is fully independent of the other children.
func driveChild(ctx context.Context, orch *orchClient, name, target string, spec jobSpec, readyWait time.Duration, collectDir string, c *child) {
	c.started = time.Now()
	deadline := time.Now().Add(readyWait)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			c.err = ctx.Err()
			return
		}
		up, err := orch.agentReady(name)
		if err == nil && up {
			c.ready = true
			break
		}
		time.Sleep(3 * time.Second)
	}
	if !c.ready {
		c.err = fmt.Errorf("agent never appeared within %s (runner may not have started: quota/queue/failure)", readyWait)
		log.Printf("child %s (%s): %v", name, target, c.err)
		return
	}
	log.Printf("child %s (%s) is UP; running the command", name, target)

	// talk to it exactly like a local operator would, through the relay.
	cl, raw, err := dialAgentkitLocal(orch.base, name, orch.key)
	if err != nil {
		c.err = err
		return
	}
	defer raw.Close()
	defer cl.Close()
	pingCtx, pc := context.WithTimeout(context.Background(), 30*time.Second)
	err = cl.Ping(pingCtx)
	pc()
	if err != nil {
		c.err = fmt.Errorf("ping: %w", err)
		return
	}
	runCtx, rc := context.WithTimeout(context.Background(), 5*time.Minute)
	defer rc()
	var id string
	if spec.script != "" {
		id, err = cl.RunScript(runCtx, spec.lang, spec.script)
	} else {
		id, err = cl.Start(runCtx, spec.shell)
	}
	if err != nil {
		c.err = err
		return
	}
	var lines []string
	j, err := cl.Follow(runCtx, id, func(s string) {
		for _, ln := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
			lines = append(lines, ln)
		}
	})
	if err != nil {
		c.err = err
	}
	c.out = lines
	if j != nil {
		c.exit = int(j.Exit)
	}
	log.Printf("child %s (%s): exit %d", name, target, c.exit)

	// Collect artifacts the script declared with lines "artifact: <remote-path>". We pull each with
	// agentkit's streamed file transfer (Download), over the SAME agent connection — no GitHub
	// artifact, no release, nothing but our own system. Save under <collectDir>/<child>/<base>.
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "RESULT:") {
			c.results = append(c.results, strings.TrimSpace(strings.TrimPrefix(t, "RESULT:")))
		} else if strings.HasPrefix(t, "stage:") {
			c.stages = append(c.stages, strings.TrimSpace(strings.TrimPrefix(t, "stage:")))
		}
	}
	remotes := parseArtifacts(lines)
	if len(remotes) == 0 {
		return
	}
	dir := filepath.Join(collectDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		c.err = fmt.Errorf("mkdir collect dir: %w", err)
		return
	}
	for _, remote := range remotes {
		local := filepath.Join(dir, filepath.Base(remote))
		f, err := os.Create(local)
		if err != nil {
			log.Printf("child %s: open %s: %v", name, local, err)
			continue
		}
		dlCtx, dc := context.WithTimeout(context.Background(), 10*time.Minute)
		n, err := cl.Download(dlCtx, remote, f)
		dc()
		f.Close()
		if err != nil {
			os.Remove(local)
			log.Printf("child %s: download %s: %v", name, remote, err)
			c.err = fmt.Errorf("download %s: %w", remote, err)
			continue
		}
		sum := sha256File(local)
		log.Printf("child %s: collected %s (%d bytes, sha256 %s)", name, filepath.Base(local), n, sum[:12])
		c.artifacts = append(c.artifacts, local)
	}
}

// parseArtifacts finds lines of the form "artifact: <path>" (and a tolerant "ARTIFACT <path>").
func parseArtifacts(lines []string) []string {
	var out []string
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		low := strings.ToLower(t)
		var p string
		switch {
		case strings.HasPrefix(low, "artifact:"):
			p = strings.TrimSpace(t[len("artifact:"):])
		case strings.HasPrefix(low, "artifact "):
			p = strings.TrimSpace(t[len("artifact "):])
		}
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

func sha256File(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ---- relay helpers ----------------------------------------------------------------------

type orchClient struct {
	base string
	key  string
}

func (o *orchClient) mintSecret(jobname, user string) (secret, addr string, err error) {
	var sec struct {
		Secret string `json:"secret"`
	}
	if err := postJSON(o.base+"/secret", o.key, map[string]string{"jobname": jobname, "user": user}, &sec); err != nil {
		return "", "", err
	}
	var info struct {
		Addr string `json:"addr"`
	}
	if err := getJSON(o.base+"/info", &info); err != nil {
		return "", "", err
	}
	return sec.Secret, info.Addr, nil
}

func (o *orchClient) agentReady(jobname string) (bool, error) {
	var out struct {
		Agents []struct {
			Jobname string `json:"jobname"`
		} `json:"agents"`
	}
	if err := getJSONKey(o.base+"/agents", o.key, &out); err != nil {
		return false, err
	}
	for _, a := range out.Agents {
		if a.Jobname == jobname {
			return true, nil
		}
	}
	return false, nil
}

// ---- github dispatch --------------------------------------------------------------------

func ghDispatch(token, repo, workflow, ref string, inputs map[string]string) (int64, error) {
	// Remember the newest run before dispatch so we can identify ours afterwards.
	before := newestRunID(token, repo, workflow)

	body, _ := json.Marshal(map[string]any{"ref": ref, "inputs": inputs})
	url := fmt.Sprintf("https://api.github.com/repos/%s/actions/workflows/%s/dispatches", repo, workflow)
	req, _ := http.NewRequest("POST", url, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, fmt.Errorf("dispatch HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	// Find our run (the newest for this workflow with id > before), for up to ~30s.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if id := newestRunID(token, repo, workflow); id > before {
			return id, nil
		}
		time.Sleep(2 * time.Second)
	}
	return 0, nil // dispatched but we could not learn the id; cancel fallback is best-effort
}

// newestRunID returns the largest run id for the workflow (0 if unknown).
func newestRunID(token, repo, workflow string) int64 {
	url := fmt.Sprintf("https://api.github.com/repos/%s/actions/workflows/%s/runs?per_page=1", repo, workflow)
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	var out struct {
		Runs []struct {
			ID int64 `json:"id"`
		} `json:"workflow_runs"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) != nil || len(out.Runs) == 0 {
		return 0
	}
	return out.Runs[0].ID
}

// cancelRun cancels a child run (best effort). Same-repo, the orchestrator's GITHUB_TOKEN may do this.
func cancelRun(token, repo string, runID int64) error {
	if runID == 0 {
		return nil
	}
	url := fmt.Sprintf("https://api.github.com/repos/%s/actions/runs/%d/cancel", repo, runID)
	req, _ := http.NewRequest("POST", url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("cancel HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

// startQuickTunnelRetry retries the quick tunnel a few times, because Cloudflare rate-limits creation
// (HTTP 429 from the tunnel store) when many are opened quickly.
func startQuickTunnelRetry(cfd string, port, tries int, gap time.Duration) (string, func(), error) {
	var lastErr error
	for i := 0; i < tries; i++ {
		u, stop, err := startQuickTunnel(cfd, port)
		if err == nil {
			return u, stop, nil
		}
		lastErr = err
		log.Printf("quick tunnel attempt %d/%d failed: %v; retrying in %s", i+1, tries, err, gap)
		time.Sleep(gap)
	}
	return "", nil, lastErr
}

// ---- quick tunnel -----------------------------------------------------------------------

var tunnelRe = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)

// startQuickTunnel runs `cloudflared tunnel --url http://127.0.0.1:<port>` and parses the public URL
// it prints. No account, no domain. Returns the URL and a stop function.
func startQuickTunnel(cfd string, port int) (string, func(), error) {
	cmd := exec.Command(cfd, "tunnel", "--url", fmt.Sprintf("http://127.0.0.1:%d", port), "--no-autoupdate")
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		return "", nil, err
	}
	urlCh := make(chan string, 1)
	go func() {
		buf := make([]byte, 4096)
		var acc []byte
		for {
			n, err := pr.Read(buf)
			if n > 0 {
				acc = append(acc, buf[:n]...)
				fmt.Fprint(os.Stderr, string(buf[:n])) // tee cloudflared output
				if m := tunnelRe.Find(acc); m != nil {
					select {
					case urlCh <- string(m):
					default:
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()
	stop := func() {
		_ = pw.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	select {
	case u := <-urlCh:
		return u, stop, nil
	case <-time.After(45 * time.Second):
		stop()
		return "", nil, fmt.Errorf("cloudflared did not print a trycloudflare URL in 45s")
	}
}

// ---- small io helpers -------------------------------------------------------------------

func postJSON(url, key string, in, out any) error {
	b, _ := json.Marshal(in)
	req, _ := http.NewRequest("POST", url, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func getJSONKey(url, key string, out any) error {
	req, _ := http.NewRequest("GET", url, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func getJSON(url string, out any) error {
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s", resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 8080
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func waitHTTP(url string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if resp, err := http.Get(url); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return nil
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("not ready: %s", url)
}

func randomKey() string {
	const h = "0123456789abcdef"
	b := make([]byte, 16)
	if f, err := os.Open("/dev/urandom"); err == nil {
		f.Read(b)
		f.Close()
	}
	o := make([]byte, len(b)*2)
	for i, c := range b {
		o[i*2], o[i*2+1] = h[c>>4], h[c&0xf]
	}
	return string(o)
}

type reportRow struct {
	Jobname   string         `json:"jobname"`
	Target    string         `json:"target"`
	Ready     bool           `json:"ready"`
	Exit      int            `json:"exit"`
	Results   []string       `json:"results,omitempty"`
	Stages    []string       `json:"stages,omitempty"`
	Output    []string       `json:"output,omitempty"`
	Artifacts []artifactInfo `json:"artifacts,omitempty"`
	Error     string         `json:"error,omitempty"`
}

// artifactInfo is one file orch pulled back over the agent (agentkit streamed file transfer).
type artifactInfo struct {
	Remote string `json:"remote"`
	Local  string `json:"local"`
	Bytes  int64  `json:"bytes"`
	Sha256 string `json:"sha256"`
}

type stringSlice []string

func (s *stringSlice) String() string     { return strings.Join(*s, ",") }
func (s *stringSlice) Set(v string) error { *s = append(*s, v); return nil }

// dialAgentkitLocal connects to the relay's control channel as an operator, exactly like the CLI does.
func dialAgentkitLocal(base, job, key string) (*client.Client, *websocket.Conn, error) {
	u := strings.Replace(base, "http://", "ws://", 1) + "/ws?role=operator&jobname=" + job
	h := http.Header{}
	if key != "" {
		h.Set("Authorization", "Bearer "+key)
	}
	c, _, err := websocket.DefaultDialer.Dial(u, h)
	if err != nil {
		return nil, nil, err
	}
	c.SetReadLimit(32 << 20)
	return client.New(ws.New(c), ""), c, nil
}
