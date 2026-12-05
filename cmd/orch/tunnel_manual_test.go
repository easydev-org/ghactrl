//go:build tunnel

package main

import (
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"
)

// TestQuickTunnel starts a plain HTTP server, opens a real cloudflared quick tunnel, and checks the
// public trycloudflare URL reaches it. Run with: go test -tags tunnel -run TestQuickTunnel ./cmd/orch
func TestQuickTunnel(t *testing.T) {
	port := testFreePort(t)
	go http.ListenAndServe(fmt.Sprintf("127.0.0.1:%d", port), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("tunnel-ok"))
	}))
	time.Sleep(200 * time.Millisecond)
	u, stop, err := startQuickTunnel("/tmp/cloudflared", port)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	t.Logf("tunnel: %s", u)
	// give it a moment to register
	for i := 0; i < 20; i++ {
		resp, err := http.Get(u + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				t.Log("quick tunnel reachable")
				return
			}
		}
		time.Sleep(time.Second)
	}
	t.Fatal("tunnel not reachable in 20s")
}

var _ = net.Listen
