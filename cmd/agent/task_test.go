package main

import (
	"strings"
	"testing"
	"time"
)

func TestTaskRunsAsyncAndReportsByID(t *testing.T) {
	tt := newTaskTable()
	tk, err := tt.start("a1", "echo hello; exit 3", "")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if tk.pid == 0 {
		t.Fatal("expected a pid at start")
	}
	// wait for it to finish (it is quick)
	deadline := time.Now().Add(5 * time.Second)
	for {
		ti := tk.info(0)
		if ti.state != "running" {
			if ti.exit != 3 {
				t.Fatalf("exit = %d, want 3", ti.exit)
			}
			if !strings.Contains(ti.output, "hello") {
				t.Fatalf("output = %q", ti.output)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("task did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTaskSinceReturnsOnlyNewBytes(t *testing.T) {
	tt := newTaskTable()
	tk, err := tt.start("a2", "printf abc", "")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for tk.info(0).state == "running" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	full := tk.info(0)
	if full.output != "abc" {
		t.Fatalf("full = %q", full.output)
	}
	tail := tk.info(2) // from byte 2 -> only "c"
	if tail.output != "c" {
		t.Fatalf("since=2 output = %q, want %q", tail.output, "c")
	}
}

func TestTaskKill(t *testing.T) {
	tt := newTaskTable()
	tk, err := tt.start("a3", "sleep 30", "")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	tk.kill()
	if st := tk.info(0).state; st != "killed" {
		t.Fatalf("state after kill = %q, want killed", st)
	}
}

func TestTaskBackgroundReturnsImmediately(t *testing.T) {
	tt := newTaskTable()
	start := time.Now()
	tk, err := tt.start("a4", `nohup sh -c 'sleep 30; echo done' >/tmp/taskbg.log 2>&1 & echo launched`, "")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for tk.info(0).state == "running" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("took %v; the shell should return at once", time.Since(start))
	}
	if out := tk.info(0).output; !strings.Contains(out, "launched") {
		t.Fatalf("output = %q", out)
	}
}
