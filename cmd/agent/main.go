// Command ghactrl-agent runs INSIDE a GitHub Actions job. It is a thin shell around agentkit:
//
//   - the CONTROL channel is agentkit itself. The agent dials out to the relay and serves the agentkit
//     protocol (jobs, files, scripts, env, net_ifaces) over that WebSocket. The operator's client talks
//     to it END-TO-END; the relay only pumps bytes. So every agentkit op works here with no new relay
//     code.
//
//   - the PROXY channel is a second WebSocket to the relay for the public subdomain: the relay sends an
//     Http frame, the agent forwards it to the local target and answers HttpResp. This is the one
//     channel the relay understands, because it terminates public HTTP.
//
//   - IDENTITY: the agent adopts the registered git user.name/email by asking the relay's /ident for
//     its jobname (the dispatch recorded it).
//
//     ghactrl-agent -server wss://relay/ws -job myjob -secret S [-proxy http://localhost:8080]
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/easydev-org/agentkit/server"
	"github.com/easydev-org/agentkit/ws"

	pb "github.com/easydev-org/ghactrl/protocol/gen"
)

func main() {
	serverFlag := flag.String("server", os.Getenv("GHACTRL_SERVER"), "wss://<relay>/ws (from the dispatch)")
	job := flag.String("job", os.Getenv("GHACTRL_JOB"), "jobname (from the dispatch)")
	secret := flag.String("secret", os.Getenv("GHACTRL_SECRET"), "one-time secret (from the dispatch)")
	inst := flag.String("inst", os.Getenv("GHACTRL_INST"), "instance id (own reconnects keep the same secret)")
	target := flag.String("proxy", "", "initial local target to publish, e.g. http://localhost:8080")
	label := flag.String("label", os.Getenv("GHACTRL_LABEL"), "free label for this runner (e.g. its OS); shown by the relay /agents")
	maxRun := flag.Duration("max-runtime", 0, "exit after this long (0 = forever); a child in a fan-out sets it so its job ends cleanly")
	maxDown := flag.Duration("max-downtime", 90*time.Second, "exit if the relay is unreachable for this long (the orchestrator is gone)")
	agentLog := flag.String("agentlog", os.Getenv("GHACTRL_AGENTLOG"), "also write agent logs to this file (pulled on demand by /probe/agentlog; empty = stderr only)")
	flag.Parse()
	if *serverFlag == "" || *job == "" || *secret == "" {
		log.Fatal("ghactrl-agent needs -server, -job and -secret")
	}
	if *inst == "" {
		*inst = randHex(6)
	}
	// PULL-ON-DEMAND agent log: write to a local file (no network push). The relay only reads it when a
	// front-end/CLI asks, via the agent's own file_get. Keep it bounded so it cannot grow forever.
	if *agentLog != "" {
		if f, err := openRingFile(*agentLog, 2<<20); err == nil {
			log.SetOutput(io.MultiWriter(os.Stderr, f))
		}
	}

	var mu sync.Mutex
	tgt := *target
	getTgt := func() string { mu.Lock(); defer mu.Unlock(); return tgt }
	setTgt := func(s string) { mu.Lock(); tgt = s; mu.Unlock() }

	// Adopt the job's registered identity once.
	if u, err := identAt(*serverFlag, *job); err == nil && u.Name != "" {
		setGitIdentity(u.Name, u.Email)
		log.Printf("identity: %s <%s>", u.Name, u.Email)
	}

	// agentkit serves the CONTROL channel. It is the same Agent across reconnects, so jobs survive.
	ag := server.New(server.Options{Root: mustCwd()})
	controlURL := *serverFlag + "?role=runner&jobname=" + esc(*job) + "&secret=" + esc(*secret) +
		"&inst=" + esc(*inst) + "&label=" + esc(*label)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if *maxRun > 0 {
		ctx, cancel = context.WithTimeout(ctx, *maxRun)
		defer cancel()
	}

	// Reconnect both channels with backoff forever.
	go runControl(ctx, ag, controlURL, getTgt, *maxDown)
	go runProxy(ctx, *serverFlag, *job, *secret, *inst, getTgt, setTgt)

	// A Shutdown op from the orchestrator means "finish cleanly": exit(0) so the runner's job ends as
	// SUCCESS, not cancelled. This is the graceful finish that replaces cancelling the run.
	select {
	case <-ag.ShutdownCh():
		log.Printf("shutdown requested; exiting cleanly")
		os.Exit(0)
	case <-ctx.Done():
		os.Exit(0)
	}
}

// runControl dials the control WebSocket and serves agentkit over it, reconnecting with backoff.
func runControl(ctx context.Context, ag *server.Agent, url string, getTgt func() string, maxDown time.Duration) {
	dial := func(ctx context.Context) (io.ReadWriter, error) {
		c, _, err := websocket.DefaultDialer.Dial(url, nil)
		if err != nil {
			return nil, err
		}
		c.SetReadLimit(32 << 20)
		return ws.New(c), nil
	}
	if err := ag.Run(ctx, dial, server.RunOptions{Logf: log.Printf, MaxDowntime: maxDown}); err != nil {
		log.Printf("control channel ended: %v; agent exits", err)
		os.Exit(0)
	}
}

// runProxy dials the proxy WebSocket, serves relay Http frames to the local target, reconnecting.
func runProxy(ctx context.Context, base, job, secret, inst string, getTgt func() string, setTgt func(string)) {
	url := base + "?role=proxy&jobname=" + esc(job) + "&secret=" + esc(secret) + "&inst=" + esc(inst)
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		c, _, err := websocket.DefaultDialer.Dial(url, nil)
		if err != nil {
			log.Printf("proxy dial: %v (retrying in %s)", err, backoff)
			time.Sleep(backoff)
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		c.SetReadLimit(32 << 20)
		log.Printf("proxy bridge connected")
		serveProxyConn(c, getTgt, setTgt)
		c.Close()
		log.Printf("proxy bridge ended; reconnecting")
		time.Sleep(backoff)
	}
}

func serveProxyConn(c *websocket.Conn, getTgt func() string, setTgt func(string)) {
	var writeMu sync.Mutex
	send := func(f *pb.Frame) {
		b, _ := proto.Marshal(f)
		writeMu.Lock()
		_ = c.SetWriteDeadline(time.Now().Add(20 * time.Second))
		_ = c.WriteMessage(websocket.BinaryMessage, b)
		writeMu.Unlock()
	}
	for {
		_, msg, err := c.ReadMessage()
		if err != nil {
			return
		}
		var f pb.Frame
		if proto.Unmarshal(msg, &f) != nil {
			continue
		}
		switch {
		case f.GetRefused() != nil:
			// The relay/orchestrator says stop (e.g. its lease expired because the orchestrator was
			// killed). Exit cleanly so this runner's job ends, not hangs until max-runtime.
			log.Printf("refused by relay: %s; exiting", f.GetRefused().Reason)
			os.Exit(0)
		case f.GetHttp() != nil:
			h := f.GetHttp()
			go func(h *pb.Http) {
				status, hdrs, body := forwardTo(getTgt(), h)
				send(&pb.Frame{Payload: &pb.Frame_Httpresp{Httpresp: &pb.HttpResp{
					Id: h.Id, Status: int32(status), Headers: hdrs, Body: body}}})
			}(h)
		case f.GetSetproxy() != nil:
			nt := f.GetSetproxy().Target
			setTgt(nt)
			log.Printf("proxy target set to %q", nt)
			send(&pb.Frame{Payload: &pb.Frame_Ack{Ack: &pb.ProxyAck{Target: nt}}})
		}
	}
}

// forwardTo sends one tunneled request to the current target; "" target => 502 (not published).
func forwardTo(target string, h *pb.Http) (int, map[string]string, []byte) {
	if target == "" {
		return 502, map[string]string{"content-type": "text/plain"}, []byte("this job has no proxy target set")
	}
	url := strings.TrimRight(target, "/") + h.Path
	req, err := http.NewRequest(h.Method, url, bytes.NewReader(h.Body))
	if err != nil {
		return 502, map[string]string{"content-type": "text/plain"}, []byte("proxy: " + err.Error())
	}
	for k, v := range h.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Del("Host")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 502, map[string]string{"content-type": "text/plain"}, []byte("proxy: " + err.Error())
	}
	defer resp.Body.Close()
	out := make([]byte, 0, 4096)
	buf := make([]byte, 32*1024)
	for {
		n, e := resp.Body.Read(buf)
		out = append(out, buf[:n]...)
		if e != nil || len(out) > 32<<20 {
			break
		}
	}
	hdrs := map[string]string{}
	for k, v := range resp.Header {
		switch strings.ToLower(k) {
		case "transfer-encoding", "connection", "content-length", "keep-alive":
			continue
		}
		hdrs[k] = strings.Join(v, ", ")
	}
	return resp.StatusCode, hdrs, out
}

// identAt asks the relay for the identity registered for this jobname (the dispatch recorded it).
func identAt(server, job string) (user, error) {
	base := strings.TrimSuffix(server, "/ws")
	base = strings.Replace(base, "wss://", "https://", 1)
	base = strings.Replace(base, "ws://", "http://", 1)
	resp, err := http.Get(base + "/ident?jobname=" + esc(job))
	if err != nil {
		return user{}, err
	}
	defer resp.Body.Close()
	var u user
	if resp.StatusCode != 200 {
		return user{}, nil
	}
	if err := json.NewDecoder(resp.Body).Decode(&u); err != nil {
		return user{}, err
	}
	return u, nil
}

type user struct {
	Name   string `json:"who"`
	Email  string `json:"email"`
	Avatar string `json:"avatar"`
}

// setGitIdentity writes .git config for the job's working directory.
func setGitIdentity(name, email string) {
	runQuiet("git", "config", "user.name", name)
	runQuiet("git", "config", "user.email", email)
}

func runQuiet(name string, args ...string) {
	exec.Command(name, args...).Run()
}

func mustCwd() string { c, _ := os.Getwd(); return c }

func esc(s string) string {
	const h = "0123456789ABCDEF"
	r := strings.Builder{}
	for _, c := range []byte(s) {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			r.WriteByte(c)
		} else {
			r.WriteByte('%')
			r.WriteByte(h[c>>4])
			r.WriteByte(h[c&0xf])
		}
	}
	return r.String()
}

func randHex(n int) string {
	const h = "0123456789abcdef"
	b := make([]byte, n)
	if f, err := os.Open("/dev/urandom"); err == nil {
		f.Read(b)
		f.Close()
	}
	o := make([]byte, n*2)
	for i, c := range b {
		o[i*2] = h[c>>4]
		o[i*2+1] = h[c&0xf]
	}
	return string(o)
}

// openRingFile opens (creating) a log file capped at `cap` bytes: once it would exceed cap, it is
// truncated in place so the file never grows beyond cap. Good enough for a "recent agent log" tail.
func openRingFile(path string, cap int64) (*os.File, error) {
	if d := filepath.Dir(path); d != "" {
		_ = os.MkdirAll(d, 0o755)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	if fi, e := f.Stat(); e == nil && fi.Size() > cap {
		_ = f.Truncate(0)
	}
	return f, nil
}
