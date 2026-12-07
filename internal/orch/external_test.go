package orch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/easydev-org/agentkit/server"
	"github.com/easydev-org/agentkit/ws"

	"github.com/easydev-org/ghactrl/internal/relay"
)

// TestExternalModeSharedRelay proves the OLD architecture still works through the SAME orchestration
// core: a standalone shared relay server (as the dedicated ghactrl-server would be) is launched, and
// orchd in mode=external embeds NO relay and starts NO tunnel - it just uses that server. Multiple
// orchd instances could share it, isolated by jobname. Here one orchd drives one local agent through
// the shared relay.
func TestExternalModeSharedRelay(t *testing.T) {
	// 1. the shared relay server (stand-in for the dedicated ghactrl-server on a host)
	rport := testPort(t)
	rl := relay.New(relay.Config{OperatorKey: "sharedkey"})
	rsrv := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", rport), Handler: rl.Handler()}
	go rsrv.ListenAndServe()
	defer rsrv.Close()
	base := fmt.Sprintf("http://127.0.0.1:%d", rport)
	if err := waitHTTP(base+"/healthz", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	public := fmt.Sprintf("ws://127.0.0.1:%d/ws", rport)
	rl.SetAddr(public)

	// 2. orchd in external mode: no embedded relay, no tunnel
	s, err := Start(context.Background(), Config{
		Repo: "x/y", Token: "t", Mode: "external",
		RelayBase: base, PublicAddr: public, OpKey: "sharedkey",
	})
	if err != nil {
		t.Fatalf("external start: %v", err)
	}
	defer s.Close()
	if s.currentRelay() != nil {
		t.Fatal("external mode must NOT embed a relay")
	}
	if s.TunnelURL() != public {
		t.Fatalf("public = %q, want %q", s.TunnelURL(), public)
	}

	// 3. mint a secret THROUGH the shared relay and start a local agent
	job := "ext-child"
	secret, addr, err := s.mintSecret(job, "u")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(addr, fmt.Sprintf(":%d", rport)) {
		t.Fatalf("secret addr = %q, want the shared relay", addr)
	}
	go func() {
		ag := server.New(server.Options{})
		ag.Run(context.Background(), func(context.Context) (io.ReadWriter, error) {
			u := fmt.Sprintf("%s?role=runner&jobname=%s&secret=%s&inst=%s&label=t", addr, job, secret, job)
			c, _, err := websocket.DefaultDialer.Dial(u, nil)
			if err != nil {
				return nil, err
			}
			return ws.New(c), nil
		}, server.RunOptions{Logf: func(string, ...any) {}})
	}()

	// 4. the shared relay must SEE the agent (proves /agents works cross-process)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(base + "/agents?key=sharedkey")
		if err == nil {
			var out struct {
				Agents []struct {
					Jobname string `json:"jobname"`
				} `json:"agents"`
			}
			json.NewDecoder(resp.Body).Decode(&out)
			resp.Body.Close()
			for _, a := range out.Agents {
				if a.Jobname == job {
					goto ready
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("shared relay did not report the agent")
ready:

	// 5. drive it through the SAME orchestration path
	res, err := s.Run(context.Background(), job, JobSpec{Shell: "echo EXTERNAL-OK"}, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 0 || !strings.Contains(strings.Join(res.Output, "\n"), "EXTERNAL-OK") {
		t.Fatalf("run: exit=%d out=%v", res.Exit, res.Output)
	}
	_ = net.IPv4len
}
