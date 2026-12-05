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
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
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
		ctrlAddr   = flag.String("control", "127.0.0.1:0", "control API listen address")
		mode       = flag.String("mode", "quick", "where the relay lives: quick (embedded + cloudflared tunnel), external (a shared ghactrl-server), embedded (embedded + fixed -public)")
		public     = flag.String("public", "", "fixed wss://.../ws children dial (external: the server's; embedded: your fronted address)")
		opKey      = flag.String("opkey", "", "operator key (external: the shared server's key; else random)")
		relayAddr  = flag.String("relay", "", "embedded relay listen addr (embedded mode: a fixed port a proxy fronts)")
		relayBase  = flag.String("relay-base", "", "for -mode external: the shared server's http base, e.g. https://relay.example.com")
	)
	flag.Parse()
	if *repo == "" || *token == "" {
		log.Fatal("orchd needs -repo and -token (or GITHUB_REPOSITORY / GITHUB_TOKEN)")
	}

	srv, err := orch.Start(context.Background(), orch.Config{
		Repo: *repo, Workflow: *workflow, Ref: *ref, Token: *token, User: *user,
		Cloudflared: *cfd, ChildMaxRuntime: *childMax, CollectDir: *collectDir,
		Mode: *mode, PublicAddr: *public, OpKey: *opKey, RelayAddr: *relayAddr, RelayBase: *relayBase,
	})
	if err != nil {
		log.Fatalf("start: %v", err)
	}
	defer srv.Close()

	ln, err := net.Listen("tcp", *ctrlAddr)
	if err != nil {
		log.Fatalf("control listen: %v", err)
	}
	ctrlURL := "http://" + ln.Addr().String()
	mux := http.NewServeMux()

	mux.HandleFunc("/info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"tunnel": srv.TunnelURL(), "control": ctrlURL})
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
			Args    []string `json:"args"`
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
			Shell: body.Shell, Script: body.Script, Lang: body.Lang, Args: body.Args,
		}, time.Duration(to)*time.Second)
		if err != nil {
			writeJSON(w, 200, map[string]any{"error": err.Error(), "result": res})
			return
		}
		writeJSON(w, 200, res)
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
	if err := http.Serve(ln, mux); err != nil {
		log.Fatal(err)
	}
}

// (kept in a separate file for the tiny net/http plumbing)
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
