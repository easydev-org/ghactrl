package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/easydev-org/ghactrl/internal/config"
	pb "github.com/easydev-org/ghactrl/protocol/gen"
)

// taskConn is a tiny operator-side client for the async task protocol: start a task, then poll its
// state/output by id. The agent answers at once with the pid; the command itself keeps running.
//
// The gorilla connection allows only one reader at a time, so every request/response cycle is
// serialized by reqMu; that makes it safe for several tasks to be started and followed concurrently.
type taskConn struct {
	c     *websocket.Conn
	reqMu sync.Mutex
}

func dialTask(server, job string) (*taskConn, error) {
	c, err := dialOperator(server, job)
	if err != nil {
		return nil, err
	}
	return &taskConn{c: c}, nil
}

func (tc *taskConn) send(f *pb.Frame) error {
	b, _ := proto.Marshal(f)
	return tc.c.WriteMessage(websocket.BinaryMessage, b)
}

// start sends Cmd and waits for its TaskAck (the pid), NOT for the output.
func (tc *taskConn) start(id, line, cwd string) (*pb.TaskAck, error) {
	tc.reqMu.Lock()
	defer tc.reqMu.Unlock()
	if err := tc.send(&pb.Frame{Payload: &pb.Frame_Cmd{Cmd: &pb.Cmd{Id: id, Line: line, Cwd: cwd}}}); err != nil {
		return nil, err
	}
	if err := tc.c.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return nil, err
	}
	defer tc.c.SetReadDeadline(time.Time{})
	for {
		_, msg, err := tc.c.ReadMessage()
		if err != nil {
			return nil, err
		}
		var f pb.Frame
		if proto.Unmarshal(msg, &f) != nil {
			continue
		}
		if a := f.GetTaskack(); a != nil && a.Id == id {
			return a, nil
		}
	}
}

// get fetches one task's current state and output (from the start).
func (tc *taskConn) get(id string) (*pb.TaskInfo, error) {
	return tc.getSince(id, 0)
}

// getSince fetches one task, returning output only from byte `since` (for cheap tailing).
func (tc *taskConn) getSince(id string, since int64) (*pb.TaskInfo, error) {
	return tc.readInfo(&pb.Frame{Payload: &pb.Frame_Taskget{Taskget: &pb.TaskGet{Id: id, Since: since}}}, id)
}

// kill stops a task and returns its final state.
func (tc *taskConn) kill(id string) (*pb.TaskInfo, error) {
	return tc.readInfo(&pb.Frame{Payload: &pb.Frame_Taskkill{Taskkill: &pb.TaskKill{Id: id}}}, id)
}

func (tc *taskConn) readInfo(req *pb.Frame, id string) (*pb.TaskInfo, error) {
	tc.reqMu.Lock()
	defer tc.reqMu.Unlock()
	if err := tc.send(req); err != nil {
		return nil, err
	}
	if err := tc.c.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return nil, err
	}
	defer tc.c.SetReadDeadline(time.Time{})
	for {
		_, msg, err := tc.c.ReadMessage()
		if err != nil {
			return nil, err
		}
		var f pb.Frame
		if proto.Unmarshal(msg, &f) != nil {
			continue
		}
		if ti := f.GetTaskinfo(); ti != nil && ti.Id == id {
			return ti, nil
		}
	}
}

// list fetches every task on the job's agent.
func (tc *taskConn) list() ([]*pb.TaskInfo, error) {
	tc.reqMu.Lock()
	defer tc.reqMu.Unlock()
	if err := tc.send(&pb.Frame{Payload: &pb.Frame_Tasklist{Tasklist: &pb.TaskList{}}}); err != nil {
		return nil, err
	}
	if err := tc.c.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return nil, err
	}
	defer tc.c.SetReadDeadline(time.Time{})
	for {
		_, msg, err := tc.c.ReadMessage()
		if err != nil {
			return nil, err
		}
		var f pb.Frame
		if proto.Unmarshal(msg, &f) != nil {
			continue
		}
		if tis := f.GetTaskinfos(); tis != nil {
			return tis.Tasks, nil
		}
	}
}

func (tc *taskConn) Close() error { return tc.c.Close() }

// waitAgent blocks until the job's agent is present, so a task started right after connecting is not
// dropped by the relay (it only forwards Cmd while an agent is attached).
func (tc *taskConn) waitAgent() error {
	if err := tc.c.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return err
	}
	defer tc.c.SetReadDeadline(time.Time{})
	for {
		_, msg, err := tc.c.ReadMessage()
		if err != nil {
			return err
		}
		var f pb.Frame
		if proto.Unmarshal(msg, &f) == nil && f.GetState() != nil && f.GetState().Runner {
			return nil
		}
	}
}

// follow prints a task's output as it grows, then returns when the task is no longer running.
func (tc *taskConn) follow(id string) (*pb.TaskInfo, error) {
	printed := int64(0)
	for {
		ti, err := tc.getSince(id, printed)
		if err != nil {
			return nil, err
		}
		if ti.Output != "" {
			fmt.Print(ti.Output)
			printed += int64(len(ti.Output))
		}
		if ti.State != "running" {
			return ti, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func newTaskID() string { return "t" + strconv.FormatInt(time.Now().UnixNano(), 36) }

// ---- `run`: start a task and return immediately -----------------------------------------

func cmdRun(cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	server := fs.String("server", "", "server base (overrides config)")
	job := fs.String("job", "", "jobname")
	line := fs.String("line", "", "the shell line to run")
	cwd := fs.String("cwd", "", "optional working directory")
	wait := fs.Bool("wait", false, "follow the output until the task finishes")
	fs.Parse(args)

	srv := pick(*server, cfg.Server)
	require("server", srv)
	require("job (--job)", *job)
	require("line (--line)", *line)

	tc, err := dialTask(srv, *job)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	defer tc.Close()
	id := newTaskID()
	ack, err := tc.start(id, *line, *cwd)
	if err != nil {
		fmt.Fprintln(os.Stderr, "start:", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "task %s started (pid %d)\n", ack.Id, ack.Pid)
	fmt.Println(ack.Id) // stdout = the task id, so `id=$(ghactrl-cli run ...)` works
	if !*wait {
		return
	}
	ti, err := tc.follow(id)
	if err != nil {
		fmt.Fprintln(os.Stderr, "follow:", err)
		os.Exit(1)
	}
	os.Exit(int(ti.Exit))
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
	id := fs.String("id", "", "task id")
	fs.Parse(args[1:])

	srv := pick(*server, cfg.Server)
	require("server", srv)
	require("job (--job)", *job)

	tc, err := dialTask(srv, *job)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	defer tc.Close()

	switch sub {
	case "ls":
		tis, err := tc.list()
		if err != nil {
			fmt.Fprintln(os.Stderr, "list:", err)
			os.Exit(1)
		}
		if len(tis) == 0 {
			fmt.Fprintln(os.Stderr, "no tasks")
			return
		}
		for _, ti := range tis {
			fmt.Printf("%-14s %-8s exit=%-4d pid=%-7d %s\n", ti.Id, ti.State, ti.Exit, ti.Pid, firstLine(ti.Line))
		}
	case "get":
		require("id (--id)", *id)
		ti, err := tc.get(*id)
		if err != nil {
			fmt.Fprintln(os.Stderr, "get:", err)
			os.Exit(1)
		}
		printTaskInfo(ti)
	case "logs":
		require("id (--id)", *id)
		ti, err := tc.follow(*id)
		if err != nil {
			fmt.Fprintln(os.Stderr, "logs:", err)
			os.Exit(1)
		}
		os.Exit(int(ti.Exit))
	case "kill":
		require("id (--id)", *id)
		ti, err := tc.kill(*id)
		if err != nil {
			fmt.Fprintln(os.Stderr, "kill:", err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "task %s %s\n", ti.Id, ti.State)
	default:
		fmt.Fprintf(os.Stderr, "unknown task subcommand %q\n", sub)
		os.Exit(2)
	}
}

func printTaskInfo(ti *pb.TaskInfo) {
	fmt.Fprintf(os.Stderr, "id=%s state=%s exit=%d pid=%d bytes=%d truncated=%v\n",
		ti.Id, ti.State, ti.Exit, ti.Pid, ti.OutputBytes, ti.Truncated)
	fmt.Print(ti.Output)
}

func firstLine(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			return s[:i]
		}
	}
	return s
}
