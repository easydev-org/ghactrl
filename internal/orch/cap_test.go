package orch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/easydev-org/agentkit/server"
	"github.com/easydev-org/agentkit/ws"

	"github.com/easydev-org/ghactrl/internal/relay"
)

// TestRelayArtifactCapSkipsBig proves a file over the relay cap is NOT pulled through the relay; it is
// reported as skipped with a hint to use 'uploaded: <uri>'. A tiny file IS pulled.
func TestRelayArtifactCapSkipsBig(t *testing.T) {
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
		OpKey: "k", CollectDir: t.TempDir(), MaxRelayArtifact: 1024, // 1 KiB cap for the test
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	job := "cap-child"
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

	// script: make a small file, a big file, and declare both; also declare an uploaded URI.
	script := `set -e
printf 'small' > small.txt
head -c 5000 /dev/zero | tr '\0' x > big.txt
echo "artifact: $(pwd)/small.txt"
echo "artifact: $(pwd)/big.txt"
echo "uploaded: ghcr.io/org/blob:sha256-abc"
`
	res, err := s.Run(ctx, job, JobSpec{Shell: script}, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Uploaded) != 1 || !strings.Contains(res.Uploaded[0], "ghcr.io/org/blob") {
		t.Fatalf("uploaded = %v", res.Uploaded)
	}
	var small, big int
	for _, a := range res.Artifacts {
		switch {
		case strings.HasSuffix(a.Remote, "small.txt"):
			small++
			if a.Skipped || a.Bytes != 5 {
				t.Fatalf("small should be pulled: %+v", a)
			}
		case strings.HasSuffix(a.Remote, "big.txt"):
			big++
			if !a.Skipped {
				t.Fatalf("big should be skipped: %+v", a)
			}
		}
	}
	if small != 1 || big != 1 {
		t.Fatalf("small=%d big=%d artifacts=%v", small, big, res.Artifacts)
	}
}
