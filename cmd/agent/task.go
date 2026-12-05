package main

import (
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// maxTaskOutput caps how much of a task's output is sent back in one TaskInfo. The task keeps writing
// to its file regardless; OutputBytes always reports the true length.
const maxTaskOutput = 8 << 20

// task is one asynchronous command. A Cmd starts it and returns a TaskAck immediately; the command then
// runs to completion on its own goroutine, writing stdout+stderr straight to a file. An operator reads
// that file by id (TaskGet) whether the task is still running or already finished, so a long task never
// blocks anything and its output survives a reconnect (the task lives as long as the agent process).
type task struct {
	id      string
	line    string
	pid     int
	started time.Time
	path    string // the output file; created before the command starts, read on demand

	mu    sync.Mutex
	state string // "running" | "done" | "killed"
	exit  int
}

type taskTable struct {
	mu sync.Mutex
	m  map[string]*task
}

func newTaskTable() *taskTable { return &taskTable{m: map[string]*task{}} }

func (tt *taskTable) add(t *task) {
	tt.mu.Lock()
	tt.m[t.id] = t
	tt.mu.Unlock()
}

func (tt *taskTable) get(id string) *task {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	return tt.m[id]
}

func (tt *taskTable) all() []*task {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	out := make([]*task, 0, len(tt.m))
	for _, t := range tt.m {
		out = append(out, t)
	}
	return out
}

// start begins a task: it creates the output file, launches the shell in its own process group, and
// records the pid. It returns at once - the caller acknowledges with the pid and never waits.
func (tt *taskTable) start(id, line, cwd string) (*task, error) {
	f, err := os.CreateTemp("", "ghactrl-task-*")
	if err != nil {
		return nil, err
	}
	t := &task{id: id, line: line, started: time.Now(), path: f.Name(), state: "running"}
	// f stays open as the command's stdout/stderr; we close our copy after Start (the child has its own).
	argv := shellCommand(line)
	cmd := exec.Command(argv[0], argv[1:]...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Stdout, cmd.Stderr = f, f
	isolate(cmd) // its own process group, so a kill takes the whole tree
	if err := cmd.Start(); err != nil {
		f.Close()
		os.Remove(t.path)
		return nil, err
	}
	t.pid = cmd.Process.Pid
	tt.add(t)
	go func() {
		err := cmd.Wait()
		f.Close()
		t.mu.Lock()
		if t.state == "running" { // if it was killed, keep "killed"
			t.state = "done"
			t.exit = exitCode(err)
		}
		t.mu.Unlock()
	}()
	return t, nil
}

// kill stops a running task by killing its process group.
func (t *task) kill() {
	t.mu.Lock()
	if t.state != "running" {
		t.mu.Unlock()
		return
	}
	// Mark it killed BEFORE killing, so the Wait goroutine (which only ever sets "done" from
	// "running") cannot race in and record it as a normal completion.
	t.state = "killed"
	t.exit = -1
	pid := t.pid
	t.mu.Unlock()
	killGroup(pid)
}

// info snapshots the task, reading up to maxTaskOutput bytes of its output file starting at `since`.
func (t *task) info(since int64) *taskInfo {
	t.mu.Lock()
	st, code, pid := t.state, t.exit, t.pid
	t.mu.Unlock()

	var output string
	var size int64
	truncated := false
	if f, err := os.Open(t.path); err == nil {
		if fi, e := f.Stat(); e == nil {
			size = fi.Size()
		}
		if since < 0 {
			since = 0
		}
		if since < size {
			if _, e := f.Seek(since, io.SeekStart); e == nil {
				b, _ := io.ReadAll(io.LimitReader(f, maxTaskOutput))
				output = string(b)
				truncated = size-since > int64(len(b))
			}
		}
		f.Close()
	}
	return &taskInfo{
		id: t.id, line: t.line, state: st, exit: code, output: output,
		outputBytes: size, truncated: truncated, started: t.started.Unix(), pid: pid,
	}
}

// taskInfo is the plain struct info() returns, so the wire format lives in main.go (protocol types).
type taskInfo struct {
	id          string
	line        string
	state       string
	exit        int
	output      string
	outputBytes int64
	truncated   bool
	started     int64
	pid         int
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return 127
}
