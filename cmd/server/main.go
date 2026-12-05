// Command ghactrl-server is the standalone relay: the operator/agent rendezvous. It is a thin main
// over internal/relay so the same relay can also be embedded (the orchestrator does).
package main

import (
	"flag"
	"log"
	"os"

	"github.com/easydev-org/ghactrl/internal/relay"
)

func main() {
	addr := flag.String("http", ":8080", "listen address")
	flag.Parse()
	rl := relay.New(relay.Config{
		OperatorKey: os.Getenv("GHACTRL_OPERATOR_KEY"),
		Addr:        os.Getenv("GHACTRL_ADDR"),
		SecretTTL:   relay.TTLFromEnv(),
		MaxConns:    relay.EnvInt("GHACTRL_MAX_CONNS", 2000),
		MaxPerIP:    relay.EnvInt("GHACTRL_MAX_PER_IP", 30),
	})
	if os.Getenv("GHACTRL_OPERATOR_KEY") == "" {
		log.Printf("WARNING: no GHACTRL_OPERATOR_KEY; operator auth is disabled")
	}
	if os.Getenv("GHACTRL_ADDR") == "" {
		log.Printf("WARNING: no GHACTRL_ADDR; /info will return an empty address")
	}
	log.Printf("ghactrl-server on %s", *addr)
	log.Fatal(rl.ListenAndServe(*addr))
}
