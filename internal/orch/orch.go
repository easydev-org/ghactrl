// Package orch is the reusable orchestration core behind the daemon (cmd/orchd) and the one-shot
// orchestrator (cmd/orch). It owns one relay + one cloudflared quick tunnel for the lifetime of the
// process, dispatches child runners into a runners repo, and drives them over the agent. A control
// HTTP API on loopback lets a Python (or any) script spawn runners, wait for them, run staged jobs,
// collect artifacts and cancel - all the primitives a Python orchestrator needs.
package orch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/easydev-org/agentkit/client"
	agentkitpb "github.com/easydev-org/agentkit/protocol/gen"
	"github.com/easydev-org/agentkit/ws"

	"github.com/easydev-org/ghactrl/internal/relay"
)

// Config configures a Server.
type Config struct {
	Repo            string // org/repo whose workflow dispatches children (the runners repo)
	Workflow        string // child workflow file, e.g. console-child.yml
	Ref             string // git ref
	Token           string // GitHub token with actions:write
	User            string // display name for children
	OpKey           string // relay operator key ("" => random)
	Cloudflared     string // path to cloudflared ("" => "cloudflared")
	ChildMaxRuntime int    // seconds each child self-exits after (0 => 300)
	CollectDir      string // default dir to save collected files
	// MaxRelayArtifact is the largest single file pulled back THROUGH THE RELAY (default 8 MiB). Bigger
	// files must be pushed by the job to ghcr / a release and declared with "uploaded: <uri>".
	MaxRelayArtifact int64

	// Mode picks WHERE THE RELAY LIVES - the one thing that differs between the architectures:
	//
	//   "quick" (default) - the relay is EMBEDDED in this process and exposed through a cloudflared
	//                       QUICK TUNNEL (random domain, no account). Self-contained, per-run; good
	//                       for short tasks and any number of concurrent orchestration jobs (each gets
	//                       its own random domain).
	//
	//   "external"        - the relay is a SEPARATE, long-lived server (the dedicated ghactrl-server).
	//                       orchd embeds no relay and starts no tunnel: it just talks to that server for
	//                       /secret, /agents and the operator websocket, and gives children the
	//                       server's fixed wss://. MANY orchd instances can share one server, isolated
	//                       by jobname - the old architecture, still fully supported.
	//
	//   "embedded"        - the relay is embedded here but advertised at a FIXED address (PublicAddr)
	//                       that an external proxy fronts. (Kept for completeness; needs a stable proxy.)
	//
	// The orchestration itself (spawn / run / cancel / artifacts) is identical in every mode: it only
	// talks to `base`, which points at the local or the remote relay.
	Mode       string
	PublicAddr string // external: the remote relay's fixed wss://.../ws; embedded: this one's fixed wss
	RelayBase  string // external: the remote relay's http(s) base for /secret, /agents, /ws (required)
	RelayAddr  string // quick/embedded: listen address for the embedded relay ("" => 127.0.0.1:<random>)
}

// Server is a running orchestration host: relay + tunnel + control API + child registry.
type Server struct {
	cfg       Config
	rl        *relay.Relay
	relayPort int
	tunnelURL string // wss://.../ws
	stopCFD   func()
	base      string // http://127.0.0.1:<relayPort>

	mu       sync.Mutex
	children map[string]*Child
	seq      int

	// ONE operator connection per child, shared by every concurrent operation. The relay broadcasts the
	// agent's replies to every operator channel, so opening a second connection for the same jobname
	// (two parallel Jobs) makes both connections steal each other's frames (request ids both start at 1).
	// A single shared client has a per-connection id allocator and routes replies by id, so concurrent
	// calls are safe. cconns is keyed by jobname; a dead client is dialed again on next use.
	cconnMu sync.Mutex
	cconns  map[string]*client.Client
	raws    map[string]*websocket.Conn
}

// Child is one dispatched runner.
type Child struct {
	Jobname string    `json:"jobname"`
	Target  string    `json:"target"`
	RunID   int64     `json:"run_id"`
	Ready   bool      `json:"ready"`
	Spawned time.Time `json:"spawned"`
}

// Start brings up the relay and the quick tunnel and returns a ready Server.
func Start(ctx context.Context, cfg Config) (*Server, error) {
	if cfg.Workflow == "" {
		cfg.Workflow = "console-child.yml"
	}
	if cfg.Ref == "" {
		cfg.Ref = "main"
	}
	if cfg.User == "" {
		cfg.User = "agent-A"
	}
	if cfg.OpKey == "" {
		cfg.OpKey = randomKey()
	}
	if cfg.Cloudflared == "" {
		cfg.Cloudflared = "cloudflared"
	}
	if cfg.ChildMaxRuntime <= 0 {
		cfg.ChildMaxRuntime = 300
	}
	if cfg.CollectDir == "" {
		cfg.CollectDir = "artifacts"
	}
	if cfg.MaxRelayArtifact <= 0 {
		cfg.MaxRelayArtifact = 8 << 20
	}

	// external: no embedded relay at all - the whole control surface is the remote relay server.
	if cfg.Mode == "external" {
		if cfg.RelayBase == "" || cfg.PublicAddr == "" {
			return nil, fmt.Errorf("mode=external needs RelayBase (http base) and PublicAddr (wss url)")
		}
		base := strings.TrimRight(cfg.RelayBase, "/")
		s := &Server{cfg: cfg, tunnelURL: cfg.PublicAddr, base: base, children: map[string]*Child{},
			cconns: map[string]*client.Client{}, raws: map[string]*websocket.Conn{}}
		// sanity: the remote relay must be up
		if err := waitHTTP(base+"/healthz", 10*time.Second); err != nil {
			return nil, fmt.Errorf("remote relay not reachable at %s: %w", base, err)
		}
		log.Printf("orch: mode=external remote relay %s, public %s", base, cfg.PublicAddr)
		return s, nil
	}

	// quick / embedded: the relay lives in THIS process.
	listen := cfg.RelayAddr
	port := 0
	if listen == "" {
		port = freePort()
		listen = fmt.Sprintf("127.0.0.1:%d", port)
	} else if _, pstr, err := net.SplitHostPort(listen); err == nil {
		if p, e := strconv.Atoi(pstr); e == nil {
			port = p
		}
	}
	rl := relay.New(relay.Config{OperatorKey: cfg.OpKey})
	srv := &http.Server{Addr: listen, Handler: rl.Handler()}
	go srv.ListenAndServe()
	if err := waitHTTP(fmt.Sprintf("http://%s/healthz", localhostOf(listen)), 10*time.Second); err != nil {
		srv.Close()
		return nil, fmt.Errorf("relay did not start on %s: %w", listen, err)
	}
	base := fmt.Sprintf("http://%s", localhostOf(listen))

	var (
		wsURL string
		stop  func()
	)
	switch cfg.Mode {
	case "", "quick":
		tunnel, st, err := quickTunnelRetry(cfg.Cloudflared, port, 5, 10*time.Second)
		if err != nil {
			srv.Close()
			return nil, fmt.Errorf("quick tunnel: %w", err)
		}
		stop = st
		wsURL = strings.Replace(tunnel, "https://", "wss://", 1) + "/ws"
	case "embedded":
		if cfg.PublicAddr == "" {
			srv.Close()
			return nil, fmt.Errorf("mode=embedded needs PublicAddr (the fixed wss://.../ws children dial)")
		}
		wsURL = cfg.PublicAddr
	default:
		srv.Close()
		return nil, fmt.Errorf("unknown Mode %q (want quick, external or embedded)", cfg.Mode)
	}
	rl.SetAddr(wsURL)

	s := &Server{
		cfg: cfg, rl: rl, relayPort: port, tunnelURL: wsURL, stopCFD: stop,
		base: base, children: map[string]*Child{},
		cconns: map[string]*client.Client{}, raws: map[string]*websocket.Conn{},
	}
	log.Printf("orch: mode=%s relay %s, public %s", cfg.Mode, s.base, wsURL)
	return s, nil
}

// currentRelay returns the embedded relay, or nil in external mode (for tests/observability).
func (s *Server) currentRelay() *relay.Relay { return s.rl }

// TunnelURL is the public wss:// a child dials.
func (s *Server) TunnelURL() string { return s.tunnelURL }

// Close stops the tunnel and relay.
func (s *Server) Close() {
	if s.stopCFD != nil {
		s.stopCFD()
	}
}

// Spawn dispatches one child runner for a target label and returns its jobname + run id.
func (s *Server) Spawn(target string) (*Child, error) {
	s.mu.Lock()
	s.seq++
	name := fmt.Sprintf("orch-%d-%d", time.Now().Unix(), s.seq)
	s.mu.Unlock()

	secret, addr, err := s.mintSecret(name, s.cfg.User)
	if err != nil {
		return nil, fmt.Errorf("mint secret: %w", err)
	}
	inputs := map[string]string{
		"jobname": name, "secret": secret, "server": addr, "os": target,
		"max-runtime": fmt.Sprintf("%d", s.cfg.ChildMaxRuntime),
	}
	runID, err := ghDispatch(s.cfg.Token, s.cfg.Repo, s.cfg.Workflow, s.cfg.Ref, inputs)
	if err != nil {
		return nil, fmt.Errorf("dispatch: %w", err)
	}
	c := &Child{Jobname: name, Target: target, RunID: runID, Spawned: time.Now()}
	s.mu.Lock()
	s.children[name] = c
	s.mu.Unlock()
	log.Printf("orch: spawned %s (%s) run %d", name, target, runID)
	return c, nil
}

// WaitReady blocks until the child's agent appears in /agents (or the timeout).
func (s *Server) WaitReady(ctx context.Context, jobname string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if up, _ := s.agentReady(jobname); up {
			s.mu.Lock()
			if c := s.children[jobname]; c != nil {
				c.Ready = true
			}
			s.mu.Unlock()
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("agent %s never appeared within %s", jobname, timeout)
}

// JobSpec is what to run on a child.
type JobSpec struct {
	Shell  string
	Script string
	Lang   string
	Argv   []string // run this executable+args directly (no shell) - platform-portable
	Args   []string
	Cwd    string   // working directory on the runner (relative to its root or absolute)
	Env    []string // "K=V" extra environment for the job
}

// JobResult is the outcome of one job on a child (and any artifacts it declared).
type JobResult struct {
	JobID     string         `json:"job_id"`
	Exit      int            `json:"exit"`
	Output    []string       `json:"output,omitempty"`
	Results   []string       `json:"results,omitempty"`
	Stages    []string       `json:"stages,omitempty"`
	Artifacts []ArtifactInfo `json:"artifacts,omitempty"` // small files pulled over the relay
	Uploaded  []string       `json:"uploaded,omitempty"`  // large files the job pushed to ghcr/release
}

// ArtifactInfo is one file pulled back over the agent.
type ArtifactInfo struct {
	Remote  string `json:"remote"`
	Local   string `json:"local"`
	Bytes   int64  `json:"bytes"`
	Sha256  string `json:"sha256"`
	Skipped bool   `json:"skipped,omitempty"` // too big for the relay; use uploaded: (ghcr/release) instead
	Note    string `json:"note,omitempty"`
}

// Run sends one job to a child's agent and waits for it, collecting any declared artifacts.
//
// It reads the job with a RESUME-ON-DISCONNECT follow: `Job(since)` is idempotent on a byte offset, so
// if the shared operator connection drops mid-job we reconnect (replacing the cached client) and
// continue FROM THAT OFFSET instead of failing the job. This is what makes long jobs (a ~11-minute
// prepare build) survive a relay/Cloudflare hiccup: the old code let a liveness Ping on the shared
// client close it under the running Follow, so a job that had actually exited 0 was reported as "use of
// closed network connection".
//
// The SINGLE-SHARED-CONNECTION invariant is kept deliberately: the relay broadcasts every agent reply
// to all operators of a jobname, and agentkit request ids are per-client, so TWO concurrent operator
// connections would cross wires. `s.conn` always hands back the one cached client (redialing in place
// when it is dead), so there is never more than one live operator connection per jobname.
func (s *Server) Run(ctx context.Context, jobname string, spec JobSpec, timeout time.Duration) (*JobResult, error) {
	cl, err := s.conn(jobname)
	if err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := cl.Ping(runCtx); err != nil {
		return nil, fmt.Errorf("ping: %w", err)
	}

	req := &agentkitpb.ExecRequest{Cwd: spec.Cwd, Env: spec.Env, Args: spec.Args}
	switch {
	case len(spec.Argv) > 0:
		req.Argv = spec.Argv
	case spec.Script != "":
		req.Script, req.Lang = spec.Script, spec.Lang
	default:
		req.Shell = spec.Shell
	}
	id, err := cl.StartOpts(runCtx, req)
	if err != nil {
		return nil, err
	}

	var lines []string
	appendChunk := func(chunk string) {
		for _, ln := range strings.Split(strings.TrimRight(chunk, "\n"), "\n") {
			lines = append(lines, ln)
		}
	}
	var printed int64
	j, err := followResumable(runCtx, id, cl, &printed, appendChunk,
		func() (*client.Client, error) {
			// A dead shared connection is replaced in place by s.conn (it pings, closes a dead one, and
			// redials). The single-connection invariant is preserved.
			s.dropConn(jobname)
			return s.conn(jobname)
		})
	if err != nil {
		return &JobResult{JobID: id, Output: lines}, err
	}
	res := &JobResult{JobID: id, Output: lines}
	if j != nil {
		res.Exit = int(j.Exit)
	}
	return s.finishResult(res, lines, jobname, j)
}

// followResumable waits for a job to finish and returns its final JobInfo, collecting output.
//
// = WHY wait=true AND NOT A POLL LOOP ==================================================
//
// The agent implements `Job(..., wait=true)` as `<-j.done`: the reply BLOCKS until the job exits, then
// returns its state + output in one frame. So waiting for a job needs exactly ONE call, not a timer.
// The previous version ticked every 250ms: with 9 guests in parallel that is ~36 round-trips/s through
// the relay's single Cloudflare tunnel, which saturated it and made operators reconnect every ~30s
// (the debian flake). `wait=true` is ZERO traffic while the job runs - the connection just idles.
//
// RESUME ON DISCONNECT: `since` is a BYTE OFFSET and idempotent, so if the ws drops mid-wait we redial
// and reissue `wait=true` FROM THE SAME OFFSET - no output lost, no duplicates, the job keeps running.
// Give up only after `maxDown` with no successful reply.
//
// PAGINATION: one reply carries at most maxJobReply (8 MiB). A finished job with more output reports
// OutputBytes > printed; we loop (still wait=true, instant once done) from the new offset until drained.
func followResumable(ctx context.Context, id string, cl *client.Client, printed *int64,
	emit func(string), reconnect func() (*client.Client, error)) (*agentkitpb.JobInfo, error) {
	const (
		maxDown = 20 * time.Minute
		// A job with no output for a long time (apt/nix install) makes the operator<->relay<->agent
		// WebSockets IDLE, and an idle WebSocket through Cloudflare/NAT is torn down (measured:
		// 'Remote end closed connection without response' on debian's ~10-min apt). A WebSocket-level
		// ping is not enough (Cloudflare may not treat it as tunnel activity), so we send a real
		// agentkit PING over the data channel every keepAlive - a cheap request/response that crosses
		// all three hops. It also doubles as liveness: if it fails, we reconnect+resume.
		keepAlive = 25 * time.Second
	)
	var downSince time.Time
	for {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		if cl == nil {
			ncl, derr := reconnect()
			if derr != nil {
				if downSince.IsZero() {
					downSince = time.Now()
				}
				if time.Since(downSince) > maxDown {
					return nil, fmt.Errorf("job %s: agent unreachable: %w", id, derr)
				}
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(time.Second):
				}
				continue
			}
			cl = ncl
		}

		// Wait for the job in the BACKGROUND while we send keepalive PINGs on the same connection.
		type jobRes struct {
			info *agentkitpb.JobInfo
			err  error
		}
		done := make(chan jobRes, 1)
		jctx, jcancel := context.WithCancel(ctx)
		go func(c *client.Client) {
			info, err := c.Job(jctx, id, *printed, true)
			done <- jobRes{info, err}
		}(cl)

		var res jobRes
		var alive bool
	waitLoop:
		for {
			select {
			case res = <-done:
				alive = true
				break waitLoop
			case <-ctx.Done():
				jcancel()
				return nil, ctx.Err()
			case <-time.After(keepAlive):
				// App-level heartbeat: keeps every hop's ws busy AND proves the agent is still there.
				pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
				perr := cl.Ping(pctx)
				pcancel()
				if perr != nil {
					jcancel()
					res = jobRes{err: perr}
					alive = false
					break waitLoop
				}
			}
		}
		jcancel()

		if res.err != nil || !alive {
			if cerr := ctx.Err(); cerr != nil {
				return nil, cerr
			}
			if downSince.IsZero() {
				downSince = time.Now()
			}
			if time.Since(downSince) > maxDown {
				return nil, fmt.Errorf("job %s: agent unreachable for %s: %w", id, maxDown, res.err)
			}
			cl = nil
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
			}
			continue
		}

		info := res.info
		downSince = time.Time{}
		if info.Output != "" {
			emit(info.Output)
			*printed += int64(len(info.Output))
		}
		if info.State != "running" {
			// Done. If there is still output past the 8 MiB reply cap, page the rest out.
			if info.OutputBytes > *printed {
				continue
			}
			return info, nil
		}
	}
}

// finishResult builds the final JobResult: parse RESULT:/stage:/uploaded: lines and collect small
// artifacts. Shared by the normal and the reconnected paths.
func (s *Server) finishResult(res *JobResult, lines []string, jobname string, j *agentkitpb.JobInfo) (*JobResult, error) {
	if j != nil {
		res.Exit = int(j.Exit)
	}
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		switch {
		case strings.HasPrefix(t, "RESULT:"):
			res.Results = append(res.Results, strings.TrimSpace(strings.TrimPrefix(t, "RESULT:")))
		case strings.HasPrefix(t, "stage:"):
			res.Stages = append(res.Stages, strings.TrimSpace(strings.TrimPrefix(t, "stage:")))
		case strings.HasPrefix(t, "uploaded:"):
			res.Uploaded = append(res.Uploaded, strings.TrimSpace(strings.TrimPrefix(t, "uploaded:")))
		}
	}
	for _, remote := range parseArtifacts(lines) {
		cl, err := s.conn(jobname)
		if err != nil {
			continue
		}
		if sz, ok := s.remoteSize(cl, remote); ok && sz > s.cfg.MaxRelayArtifact {
			res.Artifacts = append(res.Artifacts, ArtifactInfo{
				Remote: remote, Bytes: sz, Skipped: true,
				Note: fmt.Sprintf("%d bytes > %d relay cap; push it to ghcr/a release and print 'uploaded: <uri>'", sz, s.cfg.MaxRelayArtifact),
			})
			log.Printf("orch: %s artifact %s is %d bytes, over the %d relay cap; skipped", jobname, remote, sz, s.cfg.MaxRelayArtifact)
			continue
		}
		a, err := s.pullArtifact(cl, jobname, remote)
		if err != nil {
			log.Printf("orch: %s artifact %s: %v", jobname, remote, err)
			continue
		}
		res.Artifacts = append(res.Artifacts, *a)
	}
	return res, nil
}

// remoteSize stats a path on the child (so we can refuse to pull an oversized file over the relay).
func (s *Server) remoteSize(cl *client.Client, path string) (int64, bool) {
	st, err := cl.Stat(context.Background(), path)
	if err != nil {
		return 0, false
	}
	return int64(st.Size), true
}

func (s *Server) pullArtifact(cl *client.Client, jobname, remote string) (*ArtifactInfo, error) {
	dir := filepath.Join(s.cfg.CollectDir, jobname)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	local := filepath.Join(dir, filepath.Base(remote))
	f, err := os.Create(local)
	if err != nil {
		return nil, err
	}
	dlCtx, c := context.WithTimeout(context.Background(), 10*time.Minute)
	n, err := cl.Download(dlCtx, remote, f)
	c()
	f.Close()
	if err != nil {
		os.Remove(local)
		return nil, err
	}
	return &ArtifactInfo{Remote: remote, Local: local, Bytes: n, Sha256: sha256File(local)}, nil
}

// PutFile writes one file to the child (fast path for a single small file). For many files use PutTree.
func (s *Server) PutFile(ctx context.Context, jobname, path string, data []byte, mode uint32) error {
	cl, err := s.conn(jobname)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return cl.Write(wctx, path, data, mode)
}

// PutTree uploads a whole directory tree to the child: `files` maps a path (relative to the child's
// root, or absolute) to its content. Parent directories are created by the agent on write. This is how
// a Python orchestration sends a workspace - a run script plus compose.yaml, configs, data - instead of
// only one script.
func (s *Server) PutTree(ctx context.Context, jobname string, files map[string][]byte) error {
	cl, err := s.conn(jobname)
	if err != nil {
		return err
	}
	// Per-write timeout, NOT one shared budget: a large tree is many writes, and a
	// single slow write must not exhaust a whole-tree deadline (MEASURED: a 280-file
	// upload hit 'context deadline exceeded' on the last file under a shared 5-min
	// ctx). A fresh short timeout per file keeps each write independent, with a
	// liveness ping up front.
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	pErr := cl.Ping(pctx)
	cancel()
	if pErr != nil {
		return fmt.Errorf("ping: %w", pErr)
	}
	for path, data := range files {
		mode := uint32(0o644)
		if strings.HasSuffix(path, ".sh") || strings.HasSuffix(path, ".py") {
			mode = 0o755
		}
		wctx, wcancel := context.WithTimeout(ctx, 60*time.Second)
		werr := cl.Write(wctx, path, data, mode)
		wcancel()
		if werr != nil {
			return fmt.Errorf("write %s: %w", path, werr)
		}
	}
	return nil
}

// Finish asks a child's agent to shut down cleanly (exit 0), so its GitHub run concludes SUCCESS
// instead of being cancelled. This is the preferred way to end a child that has finished its work.
func (s *Server) Finish(ctx context.Context, jobname string) error {
	cl, err := s.conn(jobname)
	if err != nil {
		return err
	}
	fctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if err := cl.Shutdown(fctx); err != nil {
		// the agent may close the socket right after replying; a read error here still means it is exiting.
		log.Printf("orch: %s shutdown ack: %v (treating as finished)", jobname, err)
	}
	s.dropConn(jobname)
	log.Printf("orch: %s finished cleanly (agent will exit 0)", jobname)
	return nil
}

// Cancel cancels a child's GitHub run (releases the runner) and forgets it.
func (s *Server) Cancel(jobname string) error {
	s.mu.Lock()
	c := s.children[jobname]
	s.mu.Unlock()
	if c == nil {
		return fmt.Errorf("no such child: %s", jobname)
	}
	s.dropConn(jobname)
	if err := cancelRun(s.cfg.Token, s.cfg.Repo, c.RunID); err != nil {
		return err
	}
	log.Printf("orch: cancelled %s run %d", jobname, c.RunID)
	return nil
}

// CancelAll cancels every child (the shutdown safety net: when the control process dies, callers stop
// reaching us, and the agent max-downtime makes children exit on their own; CancelAll is the clean path).
func (s *Server) CancelAll() {
	s.mu.Lock()
	names := make([]string, 0, len(s.children))
	for n := range s.children {
		names = append(names, n)
	}
	s.mu.Unlock()
	for _, n := range names {
		_ = s.Cancel(n)
	}
}

// StartLease runs a heartbeat: every interval it tells the relay "I am still driving these children",
// so a relay that outlives this orchestrator (external mode) can expire them if we are killed. Call it
// once after Start; it stops when ctx is done.
func (s *Server) StartLease(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.mu.Lock()
				names := make([]string, 0, len(s.children))
				for n := range s.children {
					names = append(names, n)
				}
				s.mu.Unlock()
				if len(names) == 0 {
					continue
				}
				body, _ := json.Marshal(map[string]any{"jobnames": names})
				req, _ := http.NewRequest("POST", s.base+"/lease", strings.NewReader(string(body)))
				req.Header.Set("Content-Type", "application/json")
				if s.cfg.OpKey != "" {
					req.Header.Set("Authorization", "Bearer "+s.cfg.OpKey)
				}
				if resp, err := http.DefaultClient.Do(req); err == nil {
					resp.Body.Close()
				}
			}
		}
	}()
}

// Agents lists the currently-online agents (from the relay).
func (s *Server) Agents() ([]Agent, error) {
	var out struct {
		Agents []Agent `json:"agents"`
	}
	url := s.base + "/agents"
	if s.cfg.OpKey != "" {
		url += "?key=" + urlQueryEscape(s.cfg.OpKey)
	}
	if err := getJSON(url, &out); err != nil {
		return nil, err
	}
	return out.Agents, nil
}

// SetState sets a connected runner's registry state ("running" | "idle") in the relay, so `ghactrl-cli
// ps` and debug-held runners are visible. Used for both `sandbox` and `debug=true` failures.
func (s *Server) SetState(jobname, state string) error {
	body, _ := json.Marshal(map[string]string{"jobname": jobname, "state": state})
	u := s.base + "/state"
	req, _ := http.NewRequest("POST", u, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if s.cfg.OpKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.cfg.OpKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("state HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

// Agent mirrors the relay's /agents entry.
type Agent struct {
	Jobname string `json:"jobname"`
	Label   string `json:"label"`
	Who     string `json:"who"`
	Email   string `json:"email"`
	State   string `json:"state"` // "running" | "idle" (registry lifecycle)
}

func (s *Server) agentReady(jobname string) (bool, error) {
	ags, err := s.Agents()
	if err != nil {
		return false, err
	}
	for _, a := range ags {
		if a.Jobname == jobname {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) mintSecret(jobname, user string) (secret, addr string, err error) {
	var sec struct {
		Secret string `json:"secret"`
	}
	if err := postJSON(s.base+"/secret", s.cfg.OpKey, map[string]string{"jobname": jobname, "user": user}, &sec); err != nil {
		return "", "", err
	}
	var info struct {
		Addr string `json:"addr"`
	}
	if err := getJSON(s.base+"/info", &info); err != nil {
		return "", "", err
	}
	return sec.Secret, info.Addr, nil
}

// ---- shared helpers (mirrored from cmd/orch) -------------------------------------------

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

var dispatchMu sync.Mutex // GitHub dislikes rapid concurrent dispatches; serialize + the before/after run-id scan is then race-free

func ghDispatch(token, repo, workflow, ref string, inputs map[string]string) (int64, error) {
	dispatchMu.Lock()
	defer dispatchMu.Unlock()
	return ghDispatchOnce(token, repo, workflow, ref, inputs)
}

func ghDispatchOnce(token, repo, workflow, ref string, inputs map[string]string) (int64, error) {
	before := newestRunID(token, repo, workflow)
	body, _ := json.Marshal(map[string]any{"ref": ref, "inputs": inputs})
	url := fmt.Sprintf("https://api.github.com/repos/%s/actions/workflows/%s/dispatches", repo, workflow)
	req, _ := http.NewRequest("POST", url, strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	var lastErr error
	for attempt := 1; attempt <= 4; attempt++ {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			lastErr = err
		} else {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode == http.StatusNoContent {
				lastErr = nil
				goto dispatched
			}
			lastErr = fmt.Errorf("dispatch HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
			if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
				return 0, lastErr // a 4xx will not succeed on retry
			}
		}
		time.Sleep(time.Duration(attempt) * 2 * time.Second)
	}
	return 0, lastErr
dispatched:
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if id := newestRunID(token, repo, workflow); id > before {
			return id, nil
		}
		time.Sleep(2 * time.Second)
	}
	return 0, nil
}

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

func wsURLOf(base string) string {
	b := strings.TrimRight(base, "/")
	b = strings.Replace(b, "https://", "wss://", 1)
	b = strings.Replace(b, "http://", "ws://", 1)
	return b
}

func dial(base, job, key string) (*client.Client, *websocket.Conn, error) {
	u := wsURLOf(base) + "/ws?role=operator&jobname=" + job
	h := http.Header{}
	if key != "" {
		h.Set("Authorization", "Bearer "+key)
	}
	d := *websocket.DefaultDialer
	d.HandshakeTimeout = 10 * time.Second
	c, _, err := d.Dial(u, h)
	if err != nil {
		return nil, nil, err
	}
	c.SetReadLimit(32 << 20)
	return client.New(ws.New(c), ""), c, nil
}

// conn returns the ONE shared operator client for a child (dialing it if absent), so concurrent
// operations on the same jobname multiplex over a single connection instead of fighting over the
// relay's broadcast. Callers must NOT close it; it lives until the child is finished/evicted.
func (s *Server) conn(jobname string) (*client.Client, error) {
	s.cconnMu.Lock()
	defer s.cconnMu.Unlock()
	if s.cconns == nil {
		s.cconns = map[string]*client.Client{}
	}
	if cl, ok := s.cconns[jobname]; ok {
		// liveness: a cheap ping; a dead connection is replaced below.
		pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := cl.Ping(pctx)
		cancel()
		if err == nil {
			return cl, nil
		}
		if raw := s.raws[jobname]; raw != nil {
			raw.Close()
		}
		cl.Close()
		delete(s.cconns, jobname)
		delete(s.raws, jobname)
	}
	cl, raw, err := dial(s.base, jobname, s.cfg.OpKey)
	if err != nil {
		return nil, err
	}
	s.cconns[jobname] = cl
	s.raws[jobname] = raw
	return cl, nil
}

// dropConn closes and forgets a child's shared client (on finish/cancel/evict).
func (s *Server) dropConn(jobname string) {
	s.cconnMu.Lock()
	defer s.cconnMu.Unlock()
	if raw := s.raws[jobname]; raw != nil {
		raw.Close()
	}
	if cl := s.cconns[jobname]; cl != nil {
		cl.Close()
	}
	delete(s.cconns, jobname)
	delete(s.raws, jobname)
}

var tunnelRe = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)

func quickTunnelRetry(cfd string, port, tries int, gap time.Duration) (string, func(), error) {
	var lastErr error
	for i := 0; i < tries; i++ {
		u, stop, err := quickTunnel(cfd, port)
		if err == nil {
			return u, stop, nil
		}
		lastErr = err
		log.Printf("orch: tunnel attempt %d/%d failed: %v", i+1, tries, err)
		time.Sleep(gap)
	}
	return "", nil, lastErr
}

func quickTunnel(cfd string, port int) (string, func(), error) {
	cmd := exec.Command(cfd, "tunnel", "--url", fmt.Sprintf("http://127.0.0.1:%d", port), "--no-autoupdate")
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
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
				fmt.Fprint(os.Stderr, string(buf[:n]))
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
		return "", nil, fmt.Errorf("cloudflared printed no trycloudflare URL in 45s")
	}
}

func postJSON(url, key string, in, out any) error {
	b, _ := json.Marshal(in)
	req, _ := http.NewRequest("POST", url, strings.NewReader(string(b)))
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

// localhostOf maps a listen address like "0.0.0.0:8080" or ":8080" to a dialable loopback URL host.
func localhostOf(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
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

// (test helper)
func readFile(p string) ([]byte, error) { return os.ReadFile(p) }

func urlQueryEscape(s string) string { return url.QueryEscape(s) }

// ============================ capability probe ============================

// Caps is what a runner can actually do, measured ON the agent (not guessed from its label). The
// Scheduler requests this per Task, before any Job runs, and fails the Task early if a required
// capability is missing - instead of discovering it halfway through.
type Caps struct {
	OS            string  `json:"os"`   // linux | windows | darwin (agent runtime.GOOS)
	Arch          string  `json:"arch"` // amd64 | arm64
	Python        bool    `json:"python"`
	PythonCmd     string  `json:"python_cmd"`  // resolved executable (e.g. /usr/bin/python3 or C:\...\python.exe)
	PythonLang    string  `json:"python_lang"` // the agentkit lang name for it: "python3" or "python"
	Node          bool    `json:"node"`
	NodeCmd       string  `json:"node_cmd"`
	Bash          bool    `json:"bash"`
	BashCmd       string  `json:"bash_cmd"`
	Pwsh          bool    `json:"pwsh"` // PowerShell 7 (pwsh) present
	PwshCmd       string  `json:"pwsh_cmd"`
	WinPS         bool    `json:"winps"` // Windows PowerShell (powershell.exe) present
	WinPSCmd      string  `json:"winps_cmd"`
	CMD           bool    `json:"cmd"` // Windows cmd.exe (for kind=cmd .bat scripts)
	CMDCmd        string  `json:"cmd_cmd"`
	PowerShell    bool    `json:"powershell"` // pwsh OR powershell.exe
	Docker        bool    `json:"docker"`
	DockerVersion string  `json:"docker_version,omitempty"`
	KVM           bool    `json:"kvm"`
	MemGB         float64 `json:"mem_gb"`
	DiskGB        float64 `json:"disk_gb"` // free on the DEFAULT workspace drive (D: on Windows, / elsewhere)
	Error         string  `json:"error,omitempty"`
}

// runArgvOn runs an argv job on the child and returns its combined output and exit code. No shell, so
// quoting is identical on every OS.
func runArgvOn(ctx context.Context, cl *client.Client, timeout time.Duration, argv ...string) (string, int) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	id, err := cl.StartOpts(cctx, &agentkitpb.ExecRequest{Argv: argv})
	if err != nil {
		return "", -1
	}
	var sb strings.Builder
	j, err := cl.Follow(cctx, id, func(chunk string) { sb.WriteString(chunk) })
	code := 0
	if j != nil {
		code = int(j.Exit)
	}
	if err != nil && code == 0 {
		code = -1
	}
	return sb.String(), code
}

// ProbeCaps measures the runner's capabilities. It first reads the agent `info` (OS, arch, which
// script interpreters exist and their exact paths), then probes docker (daemon reachable), KVM
// (/dev/kvm on linux), RAM and free disk with platform-specific argv commands.
func (s *Server) ProbeCaps(ctx context.Context, jobname string) (*Caps, error) {
	cl, err := s.conn(jobname)
	if err != nil {
		return nil, err
	}

	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := cl.Ping(pctx); err != nil {
		return nil, fmt.Errorf("ping: %w", err)
	}
	info, err := cl.Info(pctx)
	if err != nil {
		return nil, err
	}
	c := &Caps{OS: info.Os, Arch: info.Arch}
	// Interpreters: prefer python3, fall back to python; node is node.
	var pyFallback string
	for _, it := range info.Interpreters {
		if it == nil || !it.Available {
			continue
		}
		switch it.Lang {
		case "python3":
			c.Python, c.PythonCmd, c.PythonLang = true, it.Command, "python3"
		case "python":
			if pyFallback == "" {
				pyFallback = it.Command
			}
		case "node":
			c.Node, c.NodeCmd = true, it.Command
		case "bash":
			c.Bash, c.BashCmd = true, it.Command
		case "pwsh":
			c.Pwsh, c.PwshCmd = true, it.Command
		case "powershell":
			c.WinPS, c.WinPSCmd = true, it.Command
		case "cmd":
			c.CMD, c.CMDCmd = true, it.Command
		}
	}
	if !c.Python && pyFallback != "" {
		c.Python, c.PythonCmd, c.PythonLang = true, pyFallback, "python"
	}
	c.PowerShell = c.Pwsh || c.WinPS

	// docker: ask the daemon for its version, so a client-only install (or a down daemon) reads false.
	if out, code := runArgvOn(ctx, cl, 20*time.Second, "docker", "version", "--format", "{{.Server.Version}}"); code == 0 {
		c.Docker = true
		c.DockerVersion = strings.TrimSpace(out)
	}

	// mem + disk: platform-specific, tiny argv commands.
	switch c.OS {
	case "linux":
		// KVM capability = the host EXPOSES /dev/kvm (nested virt available). Whether the current user
		// can open it is a runtime concern the job handles (runner has passwordless sudo: chmod, or a
		// container with --device /dev/kvm). Requiring non-root r/w here wrongly failed GitHub runners
		// where /dev/kvm is root:kvm 660.
		if _, code := runArgvOn(ctx, cl, 10*time.Second, "sh", "-c", "test -e /dev/kvm"); code == 0 {
			c.KVM = true
		}
		if out, code := runArgvOn(ctx, cl, 10*time.Second, "sh", "-c",
			"awk '/MemTotal/{print $2*1024}' /proc/meminfo"); code == 0 {
			c.MemGB = parseBytesToGB(out)
		}
		// disk free on the DEFAULT working directory (the workspace lives here; no second disk to pick).
		if out, code := runArgvOn(ctx, cl, 10*time.Second, "df", "-Pk", "."); code == 0 {
			c.DiskGB = parseDfKbAvailGB(out)
		}
	case "darwin":
		if out, code := runArgvOn(ctx, cl, 10*time.Second, "sysctl", "-n", "hw.memsize"); code == 0 {
			c.MemGB = parseBytesToGB(out)
		}
		if out, code := runArgvOn(ctx, cl, 10*time.Second, "df", "-Pk", "."); code == 0 {
			c.DiskGB = parseDfKbAvailGB(out)
		}
	case "windows":
		if out, code := runArgvOn(ctx, cl, 20*time.Second, "powershell", "-NoProfile", "-Command",
			"[math]::Round((Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory/1GB,1)"); code == 0 {
			c.MemGB = parseFloatGB(out)
		}
		// free on the DEFAULT workspace drive (on Windows this is D:\, the fast/large drive - it IS the
		// working directory, so we just measure where we actually write; no second-disk logic at all).
		if out, code := runArgvOn(ctx, cl, 20*time.Second, "powershell", "-NoProfile", "-Command",
			"$d=(Get-Location).Drive.Name; [math]::Round((Get-PSDrive $d).Free/1GB,1)"); code == 0 {
			c.DiskGB = parseFloatGB(out)
		}
	}
	return c, nil
}

func parseBytesToGB(s string) float64 {
	f := strings.Fields(strings.TrimSpace(s))
	for i := len(f) - 1; i >= 0; i-- {
		if v, err := strconv.ParseFloat(f[i], 64); err == nil && v > 0 {
			return float64(int(v/1024/1024/1024*10)) / 10
		}
	}
	return 0
}

func parseFloatGB(s string) float64 {
	if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
		return v
	}
	return 0
}

// parseDfKbAvailGB reads the "Available" column (POSIX df -Pk: 1K blocks) from the last line.
func parseDfKbAvailGB(s string) float64 {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) < 2 {
		return 0
	}
	f := strings.Fields(lines[len(lines)-1])
	if len(f) < 4 {
		return 0
	}
	if kb, err := strconv.ParseFloat(f[3], 64); err == nil {
		return float64(int(kb/1024/1024*10)) / 10
	}
	return 0
}
