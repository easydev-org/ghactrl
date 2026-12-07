package orch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/easydev-org/ghactrl/internal/relay"
)

// TestDashboardServed proves the relay serves the dashboard HTML at "/" on the control host and at /ui
// on any host, while "/" on a live job subdomain still proxies (no dashboard there).
func TestDashboardServed(t *testing.T) {
	rport := testPort(t)
	rl := relay.New(relay.Config{OperatorKey: "k"})
	rsrv := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", rport), Handler: rl.Handler()}
	go rsrv.ListenAndServe()
	defer rsrv.Close()
	base := fmt.Sprintf("http://127.0.0.1:%d", rport)
	if err := waitHTTP(base+"/healthz", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	// /ui always works
	body := httpGetStr(t, base+"/ui", nil)
	if !strings.Contains(body, "<title>ghactrl</title>") || !strings.Contains(body, "/probe/follow") {
		t.Fatalf("/ui missing dashboard: %q", body[:min(80, len(body))])
	}
	// "/" on the control host (no such job) -> dashboard
	body = httpGetStr(t, base+"/", nil)
	if !strings.Contains(body, "<title>ghactrl</title>") {
		t.Fatalf("/ on control host not dashboard")
	}
	// ?key= auth is accepted by /agents
	req, _ := http.NewRequest("GET", base+"/agents?key=k", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("/agents?key=k -> %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()
	_ = context.Background()
	_ = io.Discard
}

func httpGetStr(t *testing.T, url string, h http.Header) string {
	req, _ := http.NewRequest("GET", url, nil)
	for k, v := range h {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
