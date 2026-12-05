// Command ghactrl-cli is the OPERATOR tool. It talks to the server as an operator (fixed key from
// ~/.config/ghactrl/key or $GHACTRL_OPERATOR_KEY) and never holds a runner secret.
//
//	ghactrl-cli register --server URL --name agent-A --email a@x [--avatar URL]
//	ghactrl-cli dispatch --server URL --job myjob --user agent-A --repo org/repo --workflow dev-console.yml
//	ghactrl-cli operator  --server URL --job myjob [--exec "L"] [--setproxy http://localhost:8080]
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	pb "github.com/easydev-org/ghactrl/protocol/gen"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "register":
		cmdRegister(os.Args[2:])
	case "dispatch":
		cmdDispatch(os.Args[2:])
	case "operator":
		cmdOperator(os.Args[2:])
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: ghactrl-cli <register|dispatch|operator> ...")
	os.Exit(2)
}

// opKey is the fixed operator key: $GHACTRL_OPERATOR_KEY, else ~/.config/ghactrl/key.
func opKey() string {
	if k := os.Getenv("GHACTRL_OPERATOR_KEY"); k != "" {
		return k
	}
	if p, err := os.UserConfigDir(); err == nil {
		if b, err := os.ReadFile(filepath.Join(p, "ghactrl", "key")); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return ""
}

func httpBase(server string) string {
	s := strings.TrimSuffix(server, "/ws")
	s = strings.Replace(s, "wss://", "https://", 1)
	s = strings.Replace(s, "ws://", "http://", 1)
	return s
}
func wsPath(server string) string {
	if strings.Contains(server, "/ws") {
		return server
	}
	return strings.TrimRight(server, "/") + "/ws"
}

func doJSON(method, url, key string, in, out any) error {
	var rdr *bytes.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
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

func cmdRegister(args []string) {
	fs := flag.NewFlagSet("register", flag.ExitOnError)
	server := fs.String("server", "", "server base (https://host or wss://host/ws)")
	name := fs.String("name", "", "display name (git user.name)")
	email := fs.String("email", "", "email (git user.email)")
	avatar := fs.String("avatar", "", "avatar URL (display only)")
	fs.Parse(args)
	if *server == "" || *name == "" || *email == "" {
		fmt.Fprintln(os.Stderr, "register needs --server --name --email")
		os.Exit(2)
	}
	var out struct {
		User pb.User `json:"user"`
	}
	if err := doJSON("POST", httpBase(*server)+"/register", "",
		map[string]string{"name": *name, "email": *email, "avatar": *avatar}, &out); err != nil {
		fmt.Fprintln(os.Stderr, "register:", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "registered %s <%s>\n", out.User.Name, out.User.Email)
}

func cmdDispatch(args []string) {
	fs := flag.NewFlagSet("dispatch", flag.ExitOnError)
	server := fs.String("server", "", "server base")
	job := fs.String("job", "", "jobname (required, must be unique; also the subdomain)")
	user := fs.String("user", "", "registered display name")
	repo := fs.String("repo", "", "org/repo")
	workflow := fs.String("workflow", "", "workflow file, e.g. dev-console.yml")
	ref := fs.String("ref", "main", "git ref")
	token := fs.String("token", os.Getenv("GH_TOKEN"), "GitHub token with actions:write")
	fs.Parse(args)
	if *server == "" || *job == "" || *user == "" || *repo == "" || *workflow == "" {
		fmt.Fprintln(os.Stderr, "dispatch needs --server --job --user --repo --workflow")
		os.Exit(2)
	}
	// 1) ask the server for a one-time secret bound to (jobname,user). A taken jobname is a 409 here.
	var sec struct {
		Secret  string `json:"secret"`
		Expires int64  `json:"expires"`
	}
	if err := doJSON("POST", httpBase(*server)+"/secret", opKey(),
		map[string]string{"jobname": *job, "user": *user}, &sec); err != nil {
		fmt.Fprintln(os.Stderr, "secret:", err)
		os.Exit(1)
	}
	// 2) ask the server for the public address a runner should dial
	var info struct {
		Addr string `json:"addr"`
	}
	if err := doJSON("GET", httpBase(*server)+"/info", "", nil, &info); err != nil {
		fmt.Fprintln(os.Stderr, "info:", err)
		os.Exit(1)
	}
	if info.Addr == "" {
		fmt.Fprintln(os.Stderr, "server returned an empty addr; set GHACTRL_ADDR on the server")
		os.Exit(1)
	}
	// print what is needed BEFORE dispatch, so a GitHub failure does not lose it
	fmt.Printf("job=%s\nsecret=%s\naddr=%s\nexpires=%d\n", *job, sec.Secret, info.Addr, sec.Expires)

	// 3) dispatch the workflow with (name, secret, server)
	body, _ := json.Marshal(map[string]any{
		"ref":    *ref,
		"inputs": map[string]string{"jobname": *job, "secret": sec.Secret, "server": info.Addr},
	})
	u := fmt.Sprintf("https://api.github.com/repos/%s/actions/workflows/%s/dispatches", *repo, *workflow)
	req, _ := http.NewRequest("POST", u, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+*token)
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
	fmt.Fprintf(os.Stderr, "dispatched %s %s as job %q\n", *repo, *workflow, *job)
}

func dialOperator(server, job string) (*websocket.Conn, error) {
	u := fmt.Sprintf("%s?role=operator&jobname=%s", wsPath(server), job)
	h := http.Header{}
	if k := opKey(); k != "" {
		h.Set("Authorization", "Bearer "+k)
	}
	c, _, err := websocket.DefaultDialer.Dial(u, h)
	return c, err
}

func cmdOperator(args []string) {
	fs := flag.NewFlagSet("operator", flag.ExitOnError)
	server := fs.String("server", "", "server base")
	job := fs.String("job", "", "jobname")
	exec := fs.String("exec", "", "run one shell line and exit")
	setproxy := fs.String("setproxy", "", "set the job's proxy target then exit (empty string clears)")
	fs.Parse(args)
	doSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "setproxy" {
			doSet = true
		}
	})
	if *server == "" || *job == "" {
		fmt.Fprintln(os.Stderr, "operator needs --server --job")
		os.Exit(2)
	}
	c, err := dialOperator(*server, *job)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	defer c.Close()
	c.SetReadLimit(32 << 20)

	if doSet {
		b, _ := proto.Marshal(&pb.Frame{Payload: &pb.Frame_Setproxy{Setproxy: &pb.SetProxy{Target: *setproxy}}})
		c.WriteMessage(websocket.BinaryMessage, b)
		// wait for the ack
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
	sendCmd := func(line string) {
		cid++
		b, _ := proto.Marshal(&pb.Frame{Payload: &pb.Frame_Cmd{Cmd: &pb.Cmd{Id: fmt.Sprint(cid), Line: line}}})
		c.WriteMessage(websocket.BinaryMessage, b)
	}
	pumpOut := func() {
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
				st := f.GetState()
				if st.Runner {
					fmt.Fprintf(os.Stderr, "  [agent: %s <%s>]\n", st.Who, st.Email)
				}
			case f.GetOut() != nil:
				fmt.Print(f.GetOut().Stdout)
				fmt.Fprintf(os.Stderr, "[exit %d]\n", f.GetOut().Exit)
				return
			}
		}
	}
	// wait for an agent to be present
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
		sendCmd(*exec)
		pumpOut()
		return
	}
	fmt.Fprintln(os.Stderr, "operator: type a shell line (Ctrl-D to leave)")
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		if sc.Text() == "" {
			continue
		}
		sendCmd(sc.Text())
		pumpOut()
	}
}
