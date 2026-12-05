package orch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/easydev-org/agentkit/server"
	"github.com/easydev-org/agentkit/ws"

	"github.com/easydev-org/ghactrl/internal/relay"
)

// TestPutTreeRunCwdArtifact proves the workspace feature (what the Python SDK uses): upload a folder
// (a script + data), run it with cwd set to that folder, pull back a declared artifact over the agent.
func TestPutTreeRunCwdArtifact(t *testing.T) {
	// a standalone relay (as external mode uses), on a fixed loopback port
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

	s, err := Start(context.Background(), Config{
		Repo: "x/y", Token: "t", Mode: "external", RelayBase: base, PublicAddr: public,
		OpKey: "k", CollectDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer s.Close()

	root := t.TempDir()
	job := "ws-child"
	secret, addr, err := s.mintSecret(job, "u")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		ag := server.New(server.Options{Root: root})
		ag.Run(context.Background(), func(context.Context) (io.ReadWriter, error) {
			u := fmt.Sprintf("%s?role=runner&jobname=%s&secret=%s&inst=%s&label=t", addr, job, secret, job)
			c, _, err := websocket.DefaultDialer.Dial(u, nil)
			if err != nil {
				return nil, err
			}
			return ws.New(c), nil
		}, server.RunOptions{Logf: func(string, ...any) {}})
	}()

	ctx := context.Background()
	if err := s.WaitReady(ctx, job, 10*time.Second); err != nil {
		t.Fatalf("ready: %v", err)
	}

	tree := map[string][]byte{
		"ci/run.sh":   []byte("#!/bin/sh\nset -e\ncp data.txt out.txt\necho RESULT: ok\necho artifact: \"$(pwd)/out.txt\"\n"),
		"ci/data.txt": []byte("payload-123\n"),
	}
	if err := s.PutTree(ctx, job, tree); err != nil {
		t.Fatalf("puttree: %v", err)
	}

	res, err := s.Run(ctx, job, JobSpec{Shell: "sh run.sh", Cwd: "ci"}, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 0 || !strings.Contains(strings.Join(res.Output, "\n"), "RESULT: ok") {
		t.Fatalf("run exit=%d out=%v", res.Exit, res.Output)
	}
	if len(res.Artifacts) != 1 {
		t.Fatalf("artifacts=%v", res.Artifacts)
	}
	b, _ := os.ReadFile(res.Artifacts[0].Local)
	if !strings.Contains(string(b), "payload-123") {
		t.Fatalf("artifact content = %q", b)
	}
}
