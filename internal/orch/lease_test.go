package orch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/easydev-org/agentkit/server"
	"github.com/easydev-org/agentkit/ws"

	"github.com/easydev-org/ghactrl/internal/relay"
)

// TestLeaseExpiryStopsAgent proves the "cancel orch, children stop" guarantee WITHOUT depending on the
// orchestrator catching a signal (GitHub SIGKILLs it): the relay holds a lease refreshed by orchd; when
// the orchestrator dies (no refresh), the lease expires and the relay tells the agent to exit.
func TestLeaseExpiryStopsAgent(t *testing.T) {
	os.Setenv("GHACTRL_LEASE_TTL_SEC", "3") // 3s lease for the test
	defer os.Unsetenv("GHACTRL_LEASE_TTL_SEC")

	rport := testPort(t)
	rl := relay.New(relay.Config{OperatorKey: "k"})
	rsrv := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", rport), Handler: rl.Handler()}
	go rsrv.ListenAndServe()
	defer rsrv.Close()
	base := fmt.Sprintf("http://127.0.0.1:%d", rport)
	if err := waitHTTP(base+"/healthz", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	public := fmt.Sprintf("ws://127.0.0.1:%d/ws", rport)
	rl.SetAddr(public)

	s, err := Start(context.Background(), Config{Repo: "x/y", Token: "t", Mode: "external",
		RelayBase: base, PublicAddr: public, OpKey: "k", CollectDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	job := "lease-child"
	secret, addr, err := s.mintSecret(job, "u")
	if err != nil {
		t.Fatal(err)
	}
	// the child: control agent (agentkit) + proxy socket; exit when the relay closes us.
	childDone := make(chan struct{})
	go func() {
		// control channel
		go func() {
			ag := server.New(server.Options{Root: t.TempDir()})
			ag.Run(context.Background(), func(context.Context) (io.ReadWriter, error) {
				u := fmt.Sprintf("%s?role=runner&jobname=%s&secret=%s&inst=%s&label=t", addr, job, secret, job)
				c, _, err := websocket.DefaultDialer.Dial(u, nil)
				if err != nil {
					return nil, err
				}
				return ws.New(c), nil
			}, server.RunOptions{Logf: func(string, ...any) {}})
		}()
		// proxy channel: when the relay sends Refused, we "exit"
		u := fmt.Sprintf("%s?role=proxy&jobname=%s&secret=%s&inst=%s", addr, job, secret, job)
		c, _, err := websocket.DefaultDialer.Dial(u, nil)
		if err != nil {
			close(childDone)
			return
		}
		for {
			_, _, err := c.ReadMessage()
			if err != nil {
				close(childDone)
				return
			}
			// any frame (a Refused) means stop
			close(childDone)
			return
		}
	}()

	// the orchestrator leases the job, then STOPS refreshing (simulates being SIGKILLed).
	rl.Lease([]string{job})
	// wait for lease to expire + janitor to fire (ttl 3s, janitor every 10s => up to ~13s)
	select {
	case <-childDone:
		t.Log("agent stopped after lease expired")
	case <-time.After(20 * time.Second):
		t.Fatal("agent did not stop after lease expiry")
	}
}
