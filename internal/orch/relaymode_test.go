package orch

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/easydev-org/agentkit/server"
	"github.com/easydev-org/agentkit/ws"
)

// TestRelayModeFixedAddress proves the "relay" mode works with NO quick tunnel: the embedded relay
// binds a fixed address, the public address is that same address, and a child agent that dials it is
// driven normally. The fixed address is what lets an agent reconnect after a drop (long tasks).
func TestRelayModeFixedAddress(t *testing.T) {
	port := testPort(t)
	listen := fmt.Sprintf("127.0.0.1:%d", port)
	public := fmt.Sprintf("ws://%s/ws", listen)

	s, err := Start(context.Background(), Config{
		Repo: "x/y", Token: "t", OpKey: "k",
		Mode: "embedded", PublicAddr: public, RelayAddr: listen,
	})
	if err != nil {
		t.Fatalf("start relay mode: %v", err)
	}
	defer s.Close()
	if s.TunnelURL() != public {
		t.Fatalf("public = %q, want %q", s.TunnelURL(), public)
	}

	// Start a child agent that dials the fixed address and serves the agent protocol.
	job := "relay-child"
	secret, addr, err := s.mintSecret(job, "u")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		ag := server.New(server.Options{})
		ag.Run(context.Background(), func(context.Context) (io.ReadWriter, error) {
			u := fmt.Sprintf("%s?role=runner&jobname=%s&secret=%s&inst=%s&label=t",
				addr, job, secret, job)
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
	res, err := s.Run(ctx, job, JobSpec{Shell: "echo FIXED-ADDR-OK"}, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 0 || !strings.Contains(strings.Join(res.Output, "\n"), "FIXED-ADDR-OK") {
		t.Fatalf("run: exit=%d out=%v", res.Exit, res.Output)
	}
}

func testPort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}
