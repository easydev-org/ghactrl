// Command orchd is the long-lived orchestration daemon: it owns one relay + one quick tunnel and serves
// a small REST control API on loopback. A Python (or any) script drives it with the `gharunner` SDK:
//
//	POST /spawn?target=ubuntu-latest         -> {jobname,run_id}
//	POST /wait?jobname=X&timeout=300          wait until the child's agent is up
//	POST /run?jobname=X  body={shell|script,lang,args,timeout}  -> JobResult
//	POST /cancel?jobname=X                    cancel the child's GitHub run
//	POST /cancel_all
//	GET  /agents                              currently-online agents
//	GET  /info                                {tunnel,control}
//
// It prints "GHA_CONTROL=<url>" on startup so the Python SDK can find it.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/easydev-org/ghactrl/internal/orch"
)

func main() {
	var (
		repo       = flag.String("repo", os.Getenv("GITHUB_REPOSITORY"), "runners repo (org/name)")
		workflow   = flag.String("workflow", "console-child.yml", "child workflow file")
		ref        = flag.String("ref", "main", "git ref")
		token      = flag.String("token", os.Getenv("GITHUB_TOKEN"), "token with actions:write")
		user       = flag.String("user", "agent-A", "display name for children")
		cfd        = flag.String("cloudflared", "cloudflared", "path to cloudflared")
		childMax   = flag.Int("child-max-runtime", 300, "child self-exit seconds")
		collectDir = flag.String("collect-dir", "artifacts", "where collected files go")
		maxRelay   = flag.Int64("max-relay-artifact", 0, "largest single file pulled over the relay in bytes (0 => 8 MiB); bigger files must use 'uploaded: <uri>' to ghcr/a release")
		ctrlAddr   = flag.String("control", "127.0.0.1:0", "control API listen address")
		// ONE switch for where the relay lives: leave it empty (or "quick") for a self-contained quick
		// tunnel, or give a relay URL (wss://host/ws) to use an existing shared relay server. The mode,
		// the http base and the public address are all derived from this one value.
		relayFlag = flag.String("relay", "", "relay to use: empty/\"quick\" = embedded + cloudflared tunnel; or an existing relay URL like wss://relay.example.com/ws")
		opKey     = flag.String("opkey", "", "operator key (needed when -relay points at a shared server; ignored in quick mode)")
		// advanced overrides (rarely needed)
		mode      = flag.String("mode", "", "override the derived mode: quick | external | embedded (advanced)")
		public    = flag.String("public", "", "override the advertised wss://.../ws (advanced)")
		relayAddr = flag.String("relay-listen", "", "embedded relay listen addr (advanced, embedded mode)")
	)
	flag.Parse()
	if *repo == "" || *token == "" {
		log.Fatal("orchd needs -repo and -token (or GITHUB_REPOSITORY / GITHUB_TOKEN)")
	}

	m, pub, base := resolveRelay(*relayFlag, *mode, *public)
	srv, err := orch.Start(context.Background(), orch.Config{
		Repo: *repo, Workflow: *workflow, Ref: *ref, Token: *token, User: *user,
		Cloudflared: *cfd, ChildMaxRuntime: *childMax, CollectDir: *collectDir,
		Mode: m, PublicAddr: pub, OpKey: *opKey, RelayAddr: *relayAddr, RelayBase: base,
		MaxRelayArtifact: *maxRelay,
	})
	log.Printf("orchd: relay=%q -> mode=%s public=%q", *relayFlag, m, pub)
	if err != nil {
		log.Fatalf("start: %v", err)
	}
	defer srv.Close()
	srv.StartLease(context.Background(), 15*time.Second)

	ln, err := net.Listen("tcp", *ctrlAddr)
	if err != nil {
		log.Fatalf("control listen: %v", err)
	}
	ctrlURL := "http://" + ln.Addr().String()
	mux := http.NewServeMux()

	mux.HandleFunc("/info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"tunnel": srv.TunnelURL(), "control": ctrlURL})
	})
	mux.HandleFunc("/probe", func(w http.ResponseWriter, r *http.Request) {
		job := r.URL.Query().Get("jobname")
		if job == "" {
			http.Error(w, "jobname required", 400)
			return
		}
		caps, err := srv.ProbeCaps(r.Context(), job)
		if err != nil {
			writeJSON(w, 200, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, 200, caps)
	})
	mux.HandleFunc("/agents", func(w http.ResponseWriter, r *http.Request) {
		ags, err := srv.Agents()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, 200, ags)
	})
	mux.HandleFunc("/spawn", func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("target")
		if target == "" {
			http.Error(w, "target required", 400)
			return
		}
		c, err := srv.Spawn(target)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, 200, c)
	})
	mux.HandleFunc("/wait", func(w http.ResponseWriter, r *http.Request) {
		job := r.URL.Query().Get("jobname")
		secs := atoiDefault(r.URL.Query().Get("timeout"), 300)
		if err := srv.WaitReady(r.Context(), job, time.Duration(secs)*time.Second); err != nil {
			http.Error(w, err.Error(), 504)
			return
		}
		writeJSON(w, 200, map[string]any{"jobname": job, "ready": true})
	})
	mux.HandleFunc("/run", func(w http.ResponseWriter, r *http.Request) {
		job := r.URL.Query().Get("jobname")
		var body struct {
			Shell   string   `json:"shell"`
			Script  string   `json:"script"`
			Lang    string   `json:"lang"`
			Argv    []string `json:"argv"`
			Args    []string `json:"args"`
			Cwd     string   `json:"cwd"`
			Env     []string `json:"env"`
			Timeout int      `json:"timeout"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json: "+err.Error(), 400)
			return
		}
		to := body.Timeout
		if to <= 0 {
			to = 600
		}
		res, err := srv.Run(r.Context(), job, orch.JobSpec{
			Shell: body.Shell, Script: body.Script, Lang: body.Lang, Argv: body.Argv, Args: body.Args,
			Cwd: body.Cwd, Env: body.Env,
		}, time.Duration(to)*time.Second)
		if err != nil {
			writeJSON(w, 200, map[string]any{"error": err.Error(), "result": res})
			return
		}
		writeJSON(w, 200, res)
	})
	mux.HandleFunc("/put", func(w http.ResponseWriter, r *http.Request) {
		job := r.URL.Query().Get("jobname")
		var body struct {
			Files map[string]string `json:"files"` // path -> base64 content
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json: "+err.Error(), 400)
			return
		}
		files := map[string][]byte{}
		for p, b64 := range body.Files {
			data, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				http.Error(w, "bad base64 for "+p, 400)
				return
			}
			files[p] = data
		}
		if err := srv.PutTree(r.Context(), job, files); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, 200, map[string]any{"written": len(files)})
	})
	mux.HandleFunc("/finish", func(w http.ResponseWriter, r *http.Request) {
		job := r.URL.Query().Get("jobname")
		if err := srv.Finish(r.Context(), job); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, 200, map[string]any{"finished": job})
	})
	mux.HandleFunc("/state", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Jobname string `json:"jobname"`
			State   string `json:"state"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json: "+err.Error(), 400)
			return
		}
		if err := srv.SetState(body.Jobname, body.State); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, 200, map[string]any{"jobname": body.Jobname, "state": body.State})
	})
	mux.HandleFunc("/cancel", func(w http.ResponseWriter, r *http.Request) {
		if err := srv.Cancel(r.URL.Query().Get("jobname")); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, 200, map[string]any{"cancelled": r.URL.Query().Get("jobname")})
	})
	mux.HandleFunc("/cancel_all", func(w http.ResponseWriter, r *http.Request) {
		srv.CancelAll()
		writeJSON(w, 200, map[string]any{"cancelled": "all"})
	})

	log.Printf("control API on %s", ctrlURL)
	fmt.Printf("GHA_CONTROL=%s\n", ctrlURL)

	// On SIGTERM/SIGINT, cancel every child run before exiting. GitHub also SIGKILLs the process tree
	// on job cancel (which no handler can catch), so there is ALSO a parent-death watchdog below.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sig
		log.Printf("orchd: signal received; cancelling all children")
		srv.CancelAll()
		srv.Close()
		os.Exit(143)
	}()

	// PARENT-DEATH WATCHDOG. When the orchestrator job is cancelled, GitHub kills the step's process
	// tree with SIGKILL - a signal no handler can catch - so orchd may die without cleaning up. But if
	// the parent (the shell/python driving us) is gone while the relay is a DIFFERENT host (external
	// mode), the children keep running and the shared relay never notices. So: if our parent process
	// disappears, cancel all children and exit. Linux: reparent to init (ppid==1) after the parent dies.
	if ppid := os.Getppid(); ppid > 0 {
		go func(parent int) {
			for {
				time.Sleep(2 * time.Second)
				if os.Getppid() != parent && os.Getppid() == 1 {
					log.Printf("orchd: parent (%d) is gone; cancelling all children", parent)
					srv.CancelAll()
					srv.Close()
					os.Exit(143)
				}
			}
		}(ppid)
	}

	if err := http.Serve(ln, mux); err != nil {
		log.Fatal(err)
	}
}

// (kept in a separate file for the tiny net/http plumbing)
// resolveRelay turns the single -relay switch into (mode, public wss, http base):
//
//	""/"quick"        -> quick (embedded relay + cloudflared tunnel)
//	"wss://host/ws"   -> external (that shared relay); base derived as https://host
//	"ws://host:port/ws" -> external; base derived as http://host:port
//
// The advanced -mode/-public flags override, and a wss URL given to -public forces external too.
func resolveRelay(relay, modeOverride, publicOverride string) (mode, public, base string) {
	if modeOverride != "" {
		return modeOverride, publicOverride, httpBaseOf(publicOverride)
	}
	r := strings.TrimSpace(relay)
	if publicOverride != "" && r == "" {
		return "external", publicOverride, httpBaseOf(publicOverride)
	}
	if r == "" || strings.EqualFold(r, "quick") {
		return "quick", "", ""
	}
	if strings.HasPrefix(r, "ws://") || strings.HasPrefix(r, "wss://") {
		return "external", r, httpBaseOf(r)
	}
	// a bare host -> assume https + /ws
	return "external", "wss://" + strings.TrimSuffix(r, "/") + "/ws", "https://" + strings.TrimSuffix(r, "/")
}

// httpBaseOf maps wss://host/ws -> https://host and ws://host/ws -> http://host.
func httpBaseOf(wsURL string) string {
	if wsURL == "" {
		return ""
	}
	b := strings.TrimSuffix(wsURL, "/ws")
	b = strings.Replace(b, "wss://", "https://", 1)
	b = strings.Replace(b, "ws://", "http://", 1)
	return b
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func atoiDefault(s string, d int) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return d
		}
		n = n*10 + int(c-'0')
	}
	if s == "" {
		return d
	}
	return n
}
