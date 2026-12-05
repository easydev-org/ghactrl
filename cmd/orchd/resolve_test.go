package main

import "testing"

func TestResolveRelay(t *testing.T) {
	cases := []struct {
		relay, modeOvr, pubOvr      string
		wantMode, wantPub, wantBase string
	}{
		{"", "", "", "quick", "", ""},
		{"quick", "", "", "quick", "", ""},
		{"QUICK", "", "", "quick", "", ""},
		{"wss://relay.example.com/ws", "", "", "external", "wss://relay.example.com/ws", "https://relay.example.com"},
		{"ws://127.0.0.1:8080/ws", "", "", "external", "ws://127.0.0.1:8080/ws", "http://127.0.0.1:8080"},
		{"relay.example.com", "", "", "external", "wss://relay.example.com/ws", "https://relay.example.com"},
		{"", "", "wss://x/ws", "external", "wss://x/ws", "https://x"},
		{"ignored", "quick", "", "quick", "", ""},
	}
	for _, c := range cases {
		m, p, b := resolveRelay(c.relay, c.modeOvr, c.pubOvr)
		if m != c.wantMode || p != c.wantPub || b != c.wantBase {
			t.Errorf("relay=%q modeOvr=%q pubOvr=%q -> (%q,%q,%q), want (%q,%q,%q)",
				c.relay, c.modeOvr, c.pubOvr, m, p, b, c.wantMode, c.wantPub, c.wantBase)
		}
	}
}
