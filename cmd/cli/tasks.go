package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/easydev-org/agentkit/client"
	agentkitpb "github.com/easydev-org/agentkit/protocol/gen"
	"github.com/easydev-org/agentkit/ws"

	"github.com/easydev-org/ghactrl/internal/config"
)

// dialAgentkit opens the CONTROL WebSocket to the relay and wraps it as an agentkit client. The relay
// is a dumb byte pump on this channel, so the client talks to the agent's agentkit server END-TO-END.
func dialAgentkit(cfg *config.Config, server, job string) (*client.Client, *websocket.Conn, error) {
	u := fmt.Sprintf("%s?role=operator&jobname=%s", wsPath(server), job)
	h := operatorHeader()
	c, _, err := websocket.DefaultDialer.Dial(u, h)
	if err != nil {
		return nil, nil, err
	}
	c.SetReadLimit(32 << 20)
	return client.New(ws.New(c), ""), c, nil
}

// waitAgent blocks until the relay has an agent for the job by pinging; a relay with no agent simply
// buffers nothing (the ping is answered by the agent once it connects, or times out).
func waitAgent(c *client.Client, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		ctx, cancel := contextWithTimeout(d)
		err := c.Ping(ctx)
		cancel()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func newTaskID() string { return "t" + strconv.FormatInt(time.Now().UnixNano(), 36) }

// ---- `run`: start a job and return immediately -----------------------------------------

func cmdRun(cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	server := fs.String("server", "", "server base (overrides config)")
	job := fs.String("job", "", "jobname")
	line := fs.String("line", "", "the shell line to run")
	lang := fs.String("lang", "", "run a SCRIPT in this language (python3, node, bash, ...) instead")
	file := fs.String("file", "", "read the script from this file (with --lang)")
	cwd := fs.String("cwd", "", "optional working directory")
	wait := fs.Bool("wait", false, "follow the output until the job finishes")
	var env stringSlice
	fs.Var(&env, "env", "extra environment K=V (repeatable)")
	fs.Parse(args)

	srv := pick(*server, cfg.Server)
	require("server", srv)
	require("job (--job)", *job)

	req := &agentkitpb.ExecRequest{Cwd: *cwd, Env: env}
	if *lang != "" {
		src, err := scriptSource(*file, *line)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		req.Script, req.Lang = src, *lang
	} else {
		require("line (--line)", *line)
		req.Shell = *line
	}

	c, conn, err := dialAgentkit(cfg, srv, *job)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	defer conn.Close()
	defer c.Close()
	if err := waitAgent(c, 30*time.Second); err != nil {
		fmt.Fprintln(os.Stderr, "no agent in job:", err)
		os.Exit(1)
	}

	ctx, cancel := contextWithTimeout(30 * time.Second)
	id, err := c.StartOpts(ctx, req)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start:", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "job %s started\n", id)
	fmt.Println(id) // stdout = the job id, so `id=$(ghactrl-cli run ...)` works
	if !*wait {
		return
	}
	exit := followJob(c, id)
	os.Exit(exit)
}

// ---- `task`: list / get / kill / logs ---------------------------------------------------

func cmdTask(cfg *config.Config, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: ghactrl-cli task ls|get|kill|logs --job J [--id ID]")
		os.Exit(2)
	}
	sub := args[0]
	fs := flag.NewFlagSet("task "+sub, flag.ExitOnError)
	server := fs.String("server", "", "server base (overrides config)")
	job := fs.String("job", "", "jobname")
	id := fs.String("id", "", "job id")
	fs.Parse(args[1:])

	srv := pick(*server, cfg.Server)
	require("server", srv)
	require("job (--job)", *job)

	c, conn, err := dialAgentkit(cfg, srv, *job)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	defer conn.Close()
	defer c.Close()

	switch sub {
	case "ls":
		ctx, cancel := contextWithTimeout(15 * time.Second)
		jobs, err := c.Jobs(ctx)
		cancel()
		if err != nil {
			fmt.Fprintln(os.Stderr, "list:", err)
			os.Exit(1)
		}
		if len(jobs) == 0 {
			fmt.Fprintln(os.Stderr, "no jobs")
			return
		}
		for _, j := range jobs {
			fmt.Printf("%-12s %-8s exit=%-4d pid=%-7d %s\n", j.JobId, j.State, j.Exit, j.Pid, firstLine(j.Command))
		}
	case "get":
		require("id (--id)", *id)
		ctx, cancel := contextWithTimeout(15 * time.Second)
		j, err := c.Job(ctx, *id, 0, false)
		cancel()
		if err != nil {
			fmt.Fprintln(os.Stderr, "get:", err)
			os.Exit(1)
		}
		printJob(j)
	case "logs":
		require("id (--id)", *id)
		os.Exit(followJob(c, *id))
	case "kill":
		require("id (--id)", *id)
		ctx, cancel := contextWithTimeout(15 * time.Second)
		err := c.Kill(ctx, *id)
		cancel()
		if err != nil {
			fmt.Fprintln(os.Stderr, "kill:", err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "job %s killed\n", *id)
	case "watch":
		// watch the WHOLE orch run: every child runner whose jobname starts with --prefix (or --job),
		// their jobs + state, refreshed. Uses the relay's /probe/workflow aggregate.
		prefix := *job
		if prefix == "" {
			prefix = fs.Arg(0)
		}
		require("prefix (--job or --prefix)", prefix)
		os.Exit(watchWorkflow(srv, prefix, 2*time.Second))
	default:
		fmt.Fprintf(os.Stderr, "unknown task subcommand %q\n", sub)
		os.Exit(2)
	}
}

// followJob tails a job's output to stdout and returns its exit code.
func followJob(c *client.Client, id string) int {
	ctx, cancel := contextWithCancel()
	defer cancel()
	j, err := c.Follow(ctx, id, func(s string) { fmt.Print(s) })
	if err != nil {
		fmt.Fprintln(os.Stderr, "follow:", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "[exit %d]\n", j.Exit)
	return int(j.Exit)
}

// watchWorkflow polls /probe/workflow and renders every child runner + its jobs, live, until Ctrl-C.
func watchWorkflow(srv, prefix string, every time.Duration) int {
	type runner struct {
		Jobname string   `json:"jobname"`
		Label   string   `json:"label"`
		Jobs    []string `json:"jobs"`
		Err     string   `json:"error,omitempty"`
	}
	type view struct {
		Runners []runner `json:"runners"`
	}
	for {
		var v view
		u := httpBase(srv) + "/probe/workflow?prefix=" + url.QueryEscape(prefix)
		if err := doJSON("GET", u, operatorKey(), nil, &v); err != nil {
			fmt.Fprintf(os.Stderr, "watch: %v\n", err)
			return 1
		}
		// redraw: clear screen (ANSI) and print a compact table
		fmt.Print("\033[2J\033[H")
		fmt.Printf("orch %q  (%d runner(s) online)  %s\n", prefix, len(v.Runners), time.Now().Format("15:04:05"))
		fmt.Println(strings.Repeat("-", 100))
		for _, r := range v.Runners {
			fmt.Printf("%-20s [%s]\n", r.Jobname, r.Label)
			if r.Err != "" {
				fmt.Printf("   ! %s\n", r.Err)
			}
			for _, ln := range r.Jobs {
				fmt.Printf("   %s\n", ln)
			}
		}
		if len(v.Runners) == 0 {
			fmt.Println("   (no child runners online right now)")
		}
		time.Sleep(every)
	}
}

func printJob(j *agentkitpb.JobInfo) {
	fmt.Fprintf(os.Stderr, "id=%s state=%s exit=%d pid=%d bytes=%d truncated=%v\n",
		j.JobId, j.State, j.Exit, j.Pid, j.OutputBytes, j.Truncated)
	fmt.Print(j.Output)
}

func firstLine(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			return s[:i]
		}
	}
	return s
}

func scriptSource(file, inline string) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	if inline == "" {
		return "", fmt.Errorf("--lang needs --line or --file")
	}
	return inline, nil
}

// ---- small shared helpers -----------------------------------------------------------------

func operatorHeader() http.Header {
	h := http.Header{}
	if k := operatorKey(); k != "" {
		h.Set("Authorization", "Bearer "+k)
	}
	return h
}

func contextWithTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

func contextWithCancel() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}
