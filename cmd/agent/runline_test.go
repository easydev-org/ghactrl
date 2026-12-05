package main

import "testing"

func TestRunLineBackgroundReturns(t *testing.T) {
	out, code := runLine(`nohup sh -c 'sleep 30; echo done' >/tmp/bg.log 2>&1 & echo launched`, "")
	if code != 0 || out != "launched\n" {
		t.Fatalf("got %q exit %d", out, code)
	}
}

func TestRunLineSimple(t *testing.T) {
	out, code := runLine("echo hi; exit 3", "")
	if out != "hi\n" || code != 3 {
		t.Fatalf("got %q exit %d", out, code)
	}
}
