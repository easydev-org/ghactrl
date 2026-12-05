// Command ghactrl-agent runs INSIDE a GitHub Actions job. It dials the server with the one-time SECRET
// from the dispatch (never a key), adopts the identity the server confirms (git user.name/email), runs
// the shell lines an operator sends, AND forwards public HTTP for <jobname>.<domain> to a local target.
//
// ONE WebSocket carries all of it. The target can be set at startup (-proxy) or changed at runtime by
// the operator's SetProxy frame - no redispatch needed.
//
//	ghactrl-agent -server wss://relay.example.com/ws -job myjob -secret S [-proxy http://localhost:8080]
package main

import (
	"bytes"
	"flag"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	pb "github.com/easydev-org/ghactrl/protocol/gen"
)

func main() {
	server := flag.String("server", os.Getenv("GHACTRL_SERVER"), "wss://<relay>/ws (from the dispatch)")
	job := flag.String("job", os.Getenv("GHACTRL_JOB"), "jobname (from the dispatch)")
	secret := flag.String("secret", os.Getenv("GHACTRL_SECRET"), "one-time secret (from the dispatch)")
	inst := flag.String("inst", os.Getenv("GHACTRL_INST"), "instance id (own reconnects keep the same secret)")
	target := flag.String("proxy", "", "initial local target to publish, e.g. http://localhost:8080")
	flag.Parse()
	if *server == "" || *job == "" || *secret == "" {
		log.Fatal("ghactrl-agent needs -server, -job and -secret")
	}
	if *inst == "" {
		*inst = randHex(6)
	}

	var mu sync.Mutex
	tgt := *target
	getTgt := func() string { mu.Lock(); defer mu.Unlock(); return tgt }
	setTgt := func(s string) { mu.Lock(); tgt = s; mu.Unlock() }

	backoff := time.Second
	for {
		err := run(*server, *job, *secret, *inst, getTgt, setTgt)
		if err == errRefused {
			return // the jobname has another agent / bad secret: stop, do not fight
		}
		log.Printf("connection ended: %v; reconnecting in %s", err, backoff)
		time.Sleep(backoff)
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

var errRefused = &refusedErr{}

type refusedErr struct{}

func (*refusedErr) Error() string { return "refused" }

func run(base, job, secret, inst string, getTgt func() string, setTgt func(string)) error {
	u := base + "?role=runner&jobname=" + esc(job) + "&secret=" + esc(secret) + "&inst=" + esc(inst)
	conn, _, err := websocket.DefaultDialer.Dial(u, nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetReadLimit(32 << 20)

	// Several commands may run at once (each in its own goroutine), so every write to the single
	// WebSocket must be serialized: concurrent WriteMessage calls corrupt frames.
	var writeMu sync.Mutex
	send := func(f *pb.Frame) {
		b, _ := proto.Marshal(f)
		writeMu.Lock()
		_ = conn.SetWriteDeadline(time.Now().Add(20 * time.Second))
		_ = conn.WriteMessage(websocket.BinaryMessage, b)
		writeMu.Unlock()
	}

	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		var f pb.Frame
		if proto.Unmarshal(msg, &f) != nil {
			continue
		}
		switch {
		case f.GetRefused() != nil:
			log.Printf("REFUSED: %s", f.GetRefused().Reason)
			return errRefused
		case f.GetAttached() != nil:
			a := f.GetAttached()
			if a.Role == "runner" && a.Name != "" {
				setGitIdentity(a.Name, a.Email)
				log.Printf("identity: %s <%s>", a.Name, a.Email)
			}
			send(&pb.Frame{Payload: &pb.Frame_Ready{Ready: &pb.Ready{Pid: int64(os.Getpid()), Cwd: mustCwd(), Target: getTgt()}}})
		case f.GetSetproxy() != nil:
			nt := f.GetSetproxy().Target
			setTgt(nt)
			log.Printf("proxy target set to %q", nt)
			send(&pb.Frame{Payload: &pb.Frame_Ack{Ack: &pb.ProxyAck{Target: nt}}})
		case f.GetCmd() != nil:
			c := f.GetCmd()
			// Run each command in its own goroutine so a long (or backgrounded) command never blocks the
			// read loop: a second operator line is handled immediately, and its Out comes back keyed by the
			// command's Id. send() is serialized, so concurrent replies are safe.
			go func(c *pb.Cmd) {
				out, code := runLine(c.Line, c.Cwd)
				send(&pb.Frame{Payload: &pb.Frame_Out{Out: &pb.Out{Id: c.Id, Stdout: out, Exit: int32(code)}}})
			}(c)
		case f.GetHttp() != nil:
			h := f.GetHttp()
			status, hdrs, body := forwardTo(getTgt(), h)
			send(&pb.Frame{Payload: &pb.Frame_Httpresp{Httpresp: &pb.HttpResp{
				Id: h.Id, Status: int32(status), Headers: hdrs, Body: body}}})
		case f.GetPing() != nil:
			send(&pb.Frame{Payload: &pb.Frame_Ping{Ping: &pb.Ping{At: time.Now().Unix()}}})
		}
	}
}

// forwardTo sends one tunneled request to the current target; "" target => 502 (not published).
func forwardTo(target string, h *pb.Http) (int, map[string]string, []byte) {
	if target == "" {
		return 502, map[string]string{"content-type": "text/plain"}, []byte("this job has no proxy target set")
	}
	url := strings.TrimRight(target, "/") + h.Path
	var body = bytes.NewReader(h.Body)
	req, err := http.NewRequest(h.Method, url, body)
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

// setGitIdentity writes .git config for the job's working directory so commits are attributed to the
// declared user. It uses the current working directory (the checked-out repo).
func setGitIdentity(name, email string) {
	runQuiet("git", "config", "user.name", name)
	runQuiet("git", "config", "user.email", email)
}

func runQuiet(name string, args ...string) {
	c := exec.Command(name, args...)
	c.Run()
}

func runLine(line, cwd string) (string, int) {
	argv := shellCommand(line)
	cmd := exec.Command(argv[0], argv[1:]...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	// IMPORTANT: write to real files, not to an in-memory bytes.Buffer. With a non-*os.File Writer,
	// os/exec creates a pipe and copies it in a goroutine, and cmd.Run waits for that copy to hit EOF.
	// A backgrounded grandchild (`nohup ... &`) inherits the pipe's write end and keeps it open forever,
	// so Run would block long after the shell itself exited. Files have no such EOF dependency: Run
	// returns as soon as the direct child (the shell) exits, however long the background job lives.
	f, err := os.CreateTemp("", "ghactrl-out-*")
	if err != nil {
		return "agent: " + err.Error(), 127
	}
	defer os.Remove(f.Name())
	defer f.Close()
	cmd.Stdout, cmd.Stderr = f, f
	err = cmd.Run()
	out, _ := os.ReadFile(f.Name())
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			out = append(out, []byte("\nagent: "+err.Error())...)
			code = 127
		}
	}
	return string(out), code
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
