package orch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/easydev-org/agentkit/client"
	"github.com/easydev-org/agentkit/server"
	"github.com/easydev-org/agentkit/wire"
	"github.com/easydev-org/agentkit/ws"
)

// TestFollowResumableSurvivesDrop proves the fix for long-job connection flakiness: a job is started on
// one operator connection, that connection is torn down mid-job (the relay/Cloudflare case), and
// followResumable RECONNECTS and resumes from the last byte offset - capturing the full output and the
// real exit code - instead of failing the job. The agent keeps the job across the drop, as the real
// agent does (jobs live in the Agent, not the connection).
func TestFollowResumableSurvivesDrop(t *testing.T) {
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	ag := server.New(server.Options{Token: "t", Root: t.TempDir()})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		ag.Serve(wire.NewConn(ws.New(c)))
	}))
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	dial := func() (*client.Client, error) {
		wc, _, err := websocket.DefaultDialer.Dial(url, nil)
		if err != nil {
			return nil, err
		}
		return client.New(ws.New(wc), "t"), nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Start a job that emits, pauses, then emits again and exits 0.
	c1, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	id, err := c1.Start(ctx, "printf 'first\\n'; sleep 0.8; printf 'second\\n'")
	if err != nil {
		t.Fatal(err)
	}
	// Let the first line land, then DROP the connection.
	time.Sleep(300 * time.Millisecond)
	c1.Close()

	var printed int64
	var got strings.Builder
	j, err := followResumable(ctx, id, nil, &printed, func(s string) { got.WriteString(s) }, dial)
	if err != nil {
		t.Fatalf("followResumable after drop: %v", err)
	}
	if j == nil || j.Exit != 0 {
		t.Fatalf("exit = %v, want 0", j)
	}
	out := got.String()
	if !strings.Contains(out, "first") || !strings.Contains(out, "second") {
		t.Fatalf("resumed output lost lines: %q", out)
	}
}
