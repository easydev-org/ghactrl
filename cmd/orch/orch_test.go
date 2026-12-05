package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/easydev-org/agentkit/client"
	"github.com/easydev-org/agentkit/server"
	"github.com/easydev-org/agentkit/ws"

	ghrelay "github.com/easydev-org/ghactrl/internal/relay"
)

// TestOrchDrivesEachChildIndependently exercises the orchestrator's core rule offline: children come
// up ONE AT A TIME and at different speeds, and each is driven the moment it appears — no child waits
// for another. One child is deliberately slow; one never appears at all (simulated quota failure). The
// fast children must still finish successfully.
func TestOrchDrivesEachChildIndependently(t *testing.T) {
	port := testFreePort(t)
	opKey := "testkey"
	rl := ghrelay.New(ghrelay.Config{OperatorKey: opKey})
	srv := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", port), Handler: rl.Handler()}
	go srv.ListenAndServe()
	defer srv.Close()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	if err := waitHTTP(base+"/healthz", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	rl.SetAddr(fmt.Sprintf("ws://127.0.0.1:%d/ws", port))

	// A child "runner": mint a secret, then start an agentkit agent that dials the relay with that
	// secret, exactly like a real child would.
	startChild := func(jobname string, delay time.Duration) {
		go func() {
			time.Sleep(delay) // come up at its own pace
			sec, addr, err := mint(base, opKey, jobname)
			if err != nil {
				t.Logf("child %s mint: %v", jobname, err)
				return
			}
			ag := server.New(server.Options{})
			ag.Run(context.Background(), func(context.Context) (io.ReadWriter, error) {
				u := fmt.Sprintf("%s?role=runner&jobname=%s&secret=%s&inst=%s&label=test",
					addr, jobname, sec, jobname)
				c, _, err := websocket.DefaultDialer.Dial(u, nil)
				if err != nil {
					return nil, err
				}
				return ws.New(c), nil
			}, server.RunOptions{Logf: func(string, ...any) {}})
		}()
	}

	startChild("c-fast", 0)
	startChild("c-slow", 1500*time.Millisecond)
	// "c-never" is deliberately NOT started: it models a runner that could not come up (quota).

	type res struct {
		ready bool
		exit  int
		err   error
	}
	results := map[string]*res{"c-fast": {}, "c-slow": {}, "c-never": {}}
	var mu sync.Mutex
	done := make(chan struct{})
	for _, name := range []string{"c-fast", "c-slow", "c-never"} {
		name := name
		go func() {
			orch := &orchClient{base: base, key: opKey}
			c := &child{name: name}
			driveChild(context.Background(), orch, name, "test", jobSpec{shell: "echo hi from " + name}, 8*time.Second, t.TempDir(), c)
			mu.Lock()
			results[name] = &res{ready: c.ready, exit: c.exit, err: c.err}
			mu.Unlock()
			done <- struct{}{}
		}()
	}
	for i := 0; i < 3; i++ {
		<-done
	}

	if !results["c-fast"].ready || results["c-fast"].exit != 0 {
		t.Fatalf("c-fast: %+v", results["c-fast"])
	}
	if !results["c-slow"].ready || results["c-slow"].exit != 0 {
		t.Fatalf("c-slow: %+v", results["c-slow"])
	}
	if results["c-never"].ready || results["c-never"].err == nil {
		t.Fatalf("c-never should have failed independently: %+v", results["c-never"])
	}
}

func mint(base, key, job string) (string, string, error) {
	var sec struct {
		Secret string `json:"secret"`
	}
	if err := postJSON(base+"/secret", key, map[string]string{"jobname": job, "user": "u"}, &sec); err != nil {
		return "", "", err
	}
	var info struct {
		Addr string `json:"addr"`
	}
	if err := getJSON(base+"/info", &info); err != nil {
		return "", "", err
	}
	return sec.Secret, info.Addr, nil
}

func testFreePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

var _ = client.New
var _ = exec.Command
var _ = os.Getenv

// TestArtifactCollectedOverAgent proves a file a child produces is pulled back over the agent
// (agentkit Download), not via any GitHub artifact: the script prints "artifact: <path>", orch
// downloads it, and the saved file matches.
func TestArtifactCollectedOverAgent(t *testing.T) {
	port := testFreePort(t)
	opKey := "testkey"
	rl := ghrelay.New(ghrelay.Config{OperatorKey: opKey})
	srv := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", port), Handler: rl.Handler()}
	go srv.ListenAndServe()
	defer srv.Close()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	if err := waitHTTP(base+"/healthz", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	rl.SetAddr(fmt.Sprintf("ws://127.0.0.1:%d/ws", port))

	job := "art-child"
	go func() {
		sec, addr, err := mint(base, opKey, job)
		if err != nil {
			t.Logf("mint: %v", err)
			return
		}
		ag := server.New(server.Options{})
		ag.Run(context.Background(), func(context.Context) (io.ReadWriter, error) {
			u := fmt.Sprintf("%s?role=runner&jobname=%s&secret=%s&inst=%s&label=t", addr, job, sec, job)
			c, _, err := websocket.DefaultDialer.Dial(u, nil)
			if err != nil {
				return nil, err
			}
			return ws.New(c), nil
		}, server.RunOptions{Logf: func(string, ...any) {}})
	}()

	collectDir := t.TempDir()
	// the "build" script writes a file and declares it as an artifact
	script := "set -e\n" +
		"echo BUILT-BINARY-PAYLOAD > out.bin\n" +
		"sha256sum out.bin | cut -d' ' -f1 > /tmp/want\n" +
		"echo artifact: $PWD/out.bin\n" +
		"echo done\n"

	orch := &orchClient{base: base, key: opKey}
	c := &child{name: job}
	driveChild(context.Background(), orch, job, "t", jobSpec{script: script, lang: "bash"}, 10*time.Second, collectDir, c)
	if !c.ready || c.exit != 0 {
		t.Fatalf("child: ready=%v exit=%d err=%v out=%v", c.ready, c.exit, c.err, c.out)
	}
	if len(c.artifacts) != 1 {
		t.Fatalf("expected 1 artifact, got %v (out=%v)", c.artifacts, c.out)
	}
	b, err := os.ReadFile(c.artifacts[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "BUILT-BINARY-PAYLOAD") {
		t.Fatalf("artifact content = %q", b)
	}
}
