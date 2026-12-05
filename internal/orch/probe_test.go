package orch

import (
	"context"
	"encoding/json"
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

// TestProbeWhileRunning proves the /probe endpoints let you read a RUNNING job's output over HTTP -
// the thing GitHub Actions cannot do until the step ends.
func TestProbeWhileRunning(t *testing.T) {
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

	job := "probe-child"
	secret, addr, err := s.mintSecret(job, "u")
	if err != nil {
		t.Fatal(err)
	}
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
	ctx := context.Background()
	if err := s.WaitReady(ctx, job, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	// start a slow job that prints, then sleeps
	cl, raw, err := dial(s.base, job, "k")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	defer cl.Close()
	id, err := cl.Start(ctx, "echo LIVE_ONE; sleep 3; echo LIVE_TWO")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1 * time.Second)

	// /probe/jobs should list it
	var jl struct {
		Jobs []struct {
			JobID string `json:"job_id"`
			State string `json:"state"`
		} `json:"jobs"`
	}
	probeGet(t, base+"/probe/jobs?jobname="+job, &jl)
	if len(jl.Jobs) == 0 || jl.Jobs[0].JobID != id {
		t.Fatalf("probe jobs = %+v", jl)
	}
	// /probe/job should show partial output WHILE running
	var ji struct {
		State  string `json:"state"`
		Output string `json:"output"`
	}
	probeGet(t, fmt.Sprintf("%s/probe/job?jobname=%s&id=%s&since=0", base, job, id), &ji)
	if ji.Output == "" || ji.State == "" {
		t.Fatalf("probe job = %+v", ji)
	}
	t.Logf("probe while running: state=%s output=%q", ji.State, ji.Output)
	if ji.State != "running" {
		t.Fatalf("expected running, got %q", ji.State)
	}
}

var _ = json.Marshal

// TestProbeFollowStreams proves /probe/follow streams a running job's output live over SSE.
func TestProbeFollowStreams(t *testing.T) {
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
	job := "follow-child"
	secret, addr, err := s.mintSecret(job, "u")
	if err != nil {
		t.Fatal(err)
	}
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
	ctx := context.Background()
	if err := s.WaitReady(ctx, job, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	cl, raw, err := dial(s.base, job, "k")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	defer cl.Close()
	id, _ := cl.Start(ctx, "echo ONE; sleep 1; echo TWO")

	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/probe/follow?jobname=%s&id=%s", base, job, id), nil)
	req.Header.Set("Authorization", "Bearer k")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	txt := string(body)
	if !contains(txt, "ONE") || !contains(txt, "event: done") {
		t.Fatalf("stream = %q", txt)
	}
	t.Logf("sse stream had ONE and done: %d bytes", len(body))
}

func contains(s, sub string) bool { return len(s) >= len(sub) && (s == sub || indexOf(s, sub) >= 0) }
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func probeGet(t *testing.T, url string, out any) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", "Bearer k")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("probe %s -> %d: %s", url, resp.StatusCode, b)
	}
	json.NewDecoder(resp.Body).Decode(out)
}
