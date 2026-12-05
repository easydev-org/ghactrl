// Command ghactrl-cli is the OPERATOR tool: register a display user, dispatch a job (minting a one-time
// secret), drive the console, and switch the forwarded proxy target at runtime.
//
// SETTINGS COME FROM A CONFIG FILE, AND FLAGS OVERRIDE IT. ~/.config/ghactrl/config (TOML) holds the
// server, the GitHub token, a default identity, and named targets. Any flag on a subcommand overrides
// the file for that one run; a missing flag falls back to the file. The GitHub token MUST be in the file
// (or a flag) - there is no implicit `gh` fallback.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/easydev-org/ghactrl/internal/config"
	pb "github.com/easydev-org/ghactrl/protocol/gen"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cfg, _ := loadConfig() // ignore error here; commands that need fields validate them
	switch os.Args[1] {
	case "config":
		cmdConfig(cfg, os.Args[2:])
	case "target":
		cmdTarget(cfg, os.Args[2:])
	case "register":
		cmdRegister(cfg, os.Args[2:])
	case "dispatch":
		cmdDispatch(cfg, os.Args[2:])
	case "operator":
		cmdOperator(cfg, os.Args[2:])
	case "install-workflow":
		cmdInstallWorkflow(os.Args[2:])
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: ghactrl-cli <command> [flags]

  config set <key> <value>        set server | github_token | name | email
  config show                     print the config (token masked)
  target add <alias> --repo R --workflow W [--ref main]
  target ls
  register [--name N --email E --avatar U]
  dispatch --job J [--user U] [--target T | --repo R --workflow W] [--server S] [--token T]
  operator --job J [--exec L] [--setproxy TARGET] [--server S]
  install-workflow [--dir REPO] [--name console.yml] [--force]   write the console workflow into a repo

Every flag overrides the config file (~/.config/ghactrl/config).`)
	os.Exit(2)
}

// ---- settings resolution: flag > config ------------------------------------------------

func pick(flagVal, cfgVal string) string {
	if flagVal != "" {
		return flagVal
	}
	return cfgVal
}

func require(name, v string) {
	if v == "" {
		fmt.Fprintf(os.Stderr, "missing %s (set it in %s or pass the flag)\n", name, cfgPath())
		os.Exit(2)
	}
}

func httpBase(server string) string {
	s := strings.TrimSuffix(server, "/ws")
	s = strings.Replace(s, "wss://", "https://", 1)
	s = strings.Replace(s, "ws://", "http://", 1)
	return s
}
func wsPath(server string) string {
	// accept http(s):// or ws(s):// ; return a ws(s):// URL ending in /ws
	s := server
	s = strings.Replace(s, "https://", "wss://", 1)
	s = strings.Replace(s, "http://", "ws://", 1)
	if !strings.Contains(s, "/ws") {
		s = strings.TrimRight(s, "/") + "/ws"
	}
	return s
}

func doJSON(method, url, key string, in, out any) error {
	var rdr io.Reader = bytes.NewReader(nil)
	if in != nil {
		b, _ := json.Marshal(in)
		rdr = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, url, rdr)
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var buf bytes.Buffer
		buf.ReadFrom(resp.Body)
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(buf.String()))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// ---- register ---------------------------------------------------------------------------

func cmdRegister(cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("register", flag.ExitOnError)
	server := fs.String("server", "", "server base (overrides config)")
	name := fs.String("name", "", "display name / git user.name (overrides config)")
	email := fs.String("email", "", "email / git user.email (overrides config)")
	avatar := fs.String("avatar", "", "avatar URL (display only)")
	fs.Parse(args)
	srv := pick(*server, cfg.Server)
	n := pick(*name, cfg.Name)
	e := pick(*email, cfg.Email)
	require("server", srv)
	require("name", n)
	require("email", e)
	var out struct {
		User pb.User `json:"user"`
	}
	if err := doJSON("POST", httpBase(srv)+"/register", "",
		map[string]string{"name": n, "email": e, "avatar": *avatar}, &out); err != nil {
		fmt.Fprintln(os.Stderr, "register:", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "registered %s <%s>\n", out.User.Name, out.User.Email)
}

// ---- dispatch ---------------------------------------------------------------------------

func cmdDispatch(cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("dispatch", flag.ExitOnError)
	server := fs.String("server", "", "server base (overrides config)")
	job := fs.String("job", "", "jobname (required, unique; also the subdomain)")
	user := fs.String("user", "", "registered display name")
	targetName := fs.String("target", "", "a saved target alias")
	repo := fs.String("repo", "", "org/repo (overrides target)")
	workflow := fs.String("workflow", "", "workflow file (overrides target)")
	ref := fs.String("ref", "", "git ref (overrides target)")
	token := fs.String("token", "", "GitHub token (overrides config)")
	osFlag := fs.String("os", "", "runner label input (os=...); default from target")
	var extra stringSlice
	fs.Var(&extra, "input", "extra workflow input as key=value (repeatable); may override jobname/secret/server")
	fs.Parse(args)

	srv := pick(*server, cfg.Server)
	tok := pick(*token, cfg.GitHubToken)
	rp, wf, rf, osLabel := *repo, *workflow, *ref, *osFlag
	if *targetName != "" {
		t, ok := cfg.Targets[*targetName]
		if !ok {
			fmt.Fprintf(os.Stderr, "no such target %q\n", *targetName)
			os.Exit(2)
		}
		rp, wf, rf = pick(*repo, t.Repo), pick(*workflow, t.Workflow), pick(*ref, t.Ref)
		osLabel = pick(*osFlag, t.OS)
	}
	if rf == "" {
		rf = "main"
	}
	require("server", srv)
	require("github token", tok)
	require("job (--job)", *job)
	require("user (--user)", *user)
	require("repo (--repo or --target)", rp)
	require("workflow (--workflow or --target)", wf)

	var sec struct {
		Secret  string `json:"secret"`
		Expires int64  `json:"expires"`
	}
	if err := doJSON("POST", httpBase(srv)+"/secret", operatorKey(),
		map[string]string{"jobname": *job, "user": *user}, &sec); err != nil {
		fmt.Fprintln(os.Stderr, "secret:", err)
		os.Exit(1)
	}
	var info struct {
		Addr string `json:"addr"`
	}
	if err := doJSON("GET", httpBase(srv)+"/info", "", nil, &info); err != nil {
		fmt.Fprintln(os.Stderr, "info:", err)
		os.Exit(1)
	}
	if info.Addr == "" {
		fmt.Fprintln(os.Stderr, "server /info returned an empty addr; set GHACTRL_ADDR on the server")
		os.Exit(1)
	}
	fmt.Printf("job=%s\nsecret=%s\naddr=%s\nexpires=%d\n", *job, sec.Secret, info.Addr, sec.Expires)

	inputs := map[string]string{"jobname": *job, "secret": sec.Secret, "server": info.Addr}
	if osLabel != "" {
		inputs["os"] = osLabel
	}
	for _, kv := range extra {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			fmt.Fprintf(os.Stderr, "bad --input %q: need key=value\n", kv)
			os.Exit(2)
		}
		inputs[k] = v
	}
	body, _ := json.Marshal(map[string]any{
		"ref":    rf,
		"inputs": inputs,
	})
	u := fmt.Sprintf("https://api.github.com/repos/%s/actions/workflows/%s/dispatches", rp, wf)
	req, _ := http.NewRequest("POST", u, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dispatch:", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 204 {
		var buf bytes.Buffer
		buf.ReadFrom(resp.Body)
		fmt.Fprintf(os.Stderr, "dispatch HTTP %d: %s\n", resp.StatusCode, strings.TrimSpace(buf.String()))
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "dispatched %s %s as job %q\n", rp, wf, *job)
}

// ---- operator ---------------------------------------------------------------------------

func cmdOperator(cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("operator", flag.ExitOnError)
	server := fs.String("server", "", "server base (overrides config)")
	job := fs.String("job", "", "jobname")
	exec := fs.String("exec", "", "run one shell line and exit")
	setproxy := fs.String("setproxy", "", "set the job's proxy target then exit (empty clears)")
	fs.Parse(args)
	doSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "setproxy" {
			doSet = true
		}
	})

	srv := pick(*server, cfg.Server)
	require("server", srv)
	require("job (--job)", *job)

	c, err := dialOperator(srv, *job)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	defer c.Close()
	c.SetReadLimit(32 << 20)

	if doSet {
		b, _ := proto.Marshal(&pb.Frame{Payload: &pb.Frame_Setproxy{Setproxy: &pb.SetProxy{Target: *setproxy}}})
		c.WriteMessage(websocket.BinaryMessage, b)
		for {
			_, msg, err := c.ReadMessage()
			if err != nil {
				fmt.Fprintln(os.Stderr, "no ack:", err)
				os.Exit(1)
			}
			var f pb.Frame
			if proto.Unmarshal(msg, &f) == nil && f.GetAck() != nil {
				if f.GetAck().Error != "" {
					fmt.Fprintln(os.Stderr, "ack error:", f.GetAck().Error)
					os.Exit(1)
				}
				fmt.Fprintf(os.Stderr, "proxy target now %q\n", f.GetAck().Target)
				return
			}
		}
	}

	cid := 0
	sendCmd := func(line string) string {
		cid++
		id := fmt.Sprint(cid)
		b, _ := proto.Marshal(&pb.Frame{Payload: &pb.Frame_Cmd{Cmd: &pb.Cmd{Id: id, Line: line}}})
		c.WriteMessage(websocket.BinaryMessage, b)
		return id
	}
	// printOut shows one command's result. The agent runs commands concurrently and labels each reply
	// with the command's Id, so a reply for some other (still running) command is never mistaken for ours.
	printOut := func(o *pb.Out) {
		fmt.Print(o.Stdout)
		fmt.Fprintf(os.Stderr, "[exit %d]\n", o.Exit)
	}
	c.SetReadDeadline(time.Now().Add(30 * time.Second))
	for {
		_, msg, err := c.ReadMessage()
		if err != nil {
			fmt.Fprintln(os.Stderr, "no agent in job:", err)
			os.Exit(1)
		}
		var f pb.Frame
		if proto.Unmarshal(msg, &f) == nil && f.GetState() != nil && f.GetState().Runner {
			break
		}
	}
	c.SetReadDeadline(time.Time{})

	if *exec != "" {
		want := sendCmd(*exec)
		for {
			_, msg, err := c.ReadMessage()
			if err != nil {
				fmt.Fprintln(os.Stderr, "read:", err)
				os.Exit(1)
			}
			var f pb.Frame
			if proto.Unmarshal(msg, &f) != nil {
				continue
			}
			if f.GetState() != nil && f.GetState().Runner {
				fmt.Fprintf(os.Stderr, "  [agent: %s <%s>]\n", f.GetState().Who, f.GetState().Email)
				continue
			}
			if o := f.GetOut(); o != nil && o.Id == want {
				printOut(o)
				return
			}
		}
	}

	// Interactive: a reader goroutine prints each result as soon as it arrives, so the operator can
	// fire off several commands (or a backgrounded one) without waiting for the previous reply.
	fmt.Fprintln(os.Stderr, "operator: type a shell line (Ctrl-D to leave); commands run concurrently")
	done := make(chan struct{})
	var wg sync.WaitGroup
	go func() {
		defer close(done)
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
			case f.GetState() != nil:
				if st := f.GetState(); st.Runner {
					fmt.Fprintf(os.Stderr, "  [agent: %s <%s>]\n", st.Who, st.Email)
				}
			case f.GetOut() != nil:
				printOut(f.GetOut())
				wg.Done()
			}
		}
	}()
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		if sc.Text() == "" {
			continue
		}
		wg.Add(1)
		sendCmd(sc.Text())
	}
	// stdin closed: wait for every command we sent to report, then leave.
	wg.Wait()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

func dialOperator(server, job string) (*websocket.Conn, error) {
	u := fmt.Sprintf("%s?role=operator&jobname=%s", wsPath(server), job)
	h := http.Header{}
	if k := operatorKey(); k != "" {
		h.Set("Authorization", "Bearer "+k)
	}
	c, _, err := websocket.DefaultDialer.Dial(u, h)
	return c, err
}
