package orch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/easydev-org/agentkit/server"
	"github.com/easydev-org/agentkit/ws"

	"github.com/easydev-org/ghactrl/internal/relay"
)

// TestFinishShutsAgentCleanly proves Finish() asks the agent to exit cleanly: the agent's Run returns
// (nil) on its own, i.e. an embedding main would exit(0) and the runner's job would be SUCCESS - not a
// cancelled/killed job.
func TestFinishShutsAgentCleanly(t *testing.T) {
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

	job := "finish-child"
	secret, addr, err := s.mintSecret(job, "u")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		ag := server.New(server.Options{Root: t.TempDir()})
		err := ag.Run(context.Background(), func(context.Context) (io.ReadWriter, error) {
			u := fmt.Sprintf("%s?role=runner&jobname=%s&secret=%s&inst=%s&label=t", addr, job, secret, job)
			c, _, err := websocket.DefaultDialer.Dial(u, nil)
			if err != nil {
				return nil, err
			}
			return ws.New(c), nil
		}, server.RunOptions{Logf: func(string, ...any) {}})
		done <- err
	}()

	if err := s.WaitReady(context.Background(), job, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(context.Background(), job); err != nil {
		t.Fatalf("finish: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("agent Run returned an error (should be nil/clean): %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("agent did not exit after Finish")
	}
}
