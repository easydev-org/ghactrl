package orch

import "testing"

func TestWSURLOf(t *testing.T) {
	cases := map[string]string{
		"http://127.0.0.1:8080":      "ws://127.0.0.1:8080",
		"https://relay.example.com":  "wss://relay.example.com",
		"https://relay.example.com/": "wss://relay.example.com",
		"http://host:1234/":          "ws://host:1234",
	}
	for in, want := range cases {
		if got := wsURLOf(in); got != want {
			t.Errorf("wsURLOf(%q)=%q want %q", in, got, want)
		}
	}
}
