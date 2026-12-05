package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/easydev-org/ghactrl/internal/config"
)

func loadConfig() (*config.Config, error) {
	return config.Load()
}

func cfgPath() string { return config.Path() }

// operatorKey is the fixed server operator key: $GHACTRL_OPERATOR_KEY, else ~/.config/ghactrl/key.
func operatorKey() string {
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

// ---- config subcommand ------------------------------------------------------------------

func cmdConfig(cfg *config.Config, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: ghactrl-cli config set <key> <value> | config show")
		os.Exit(2)
	}
	switch args[0] {
	case "show":
		masked := *cfg
		if masked.GitHubToken != "" {
			masked.GitHubToken = "***"
		}
		fmt.Printf("path: %s\nserver: %s\nname: %s\nemail: %s\ngithub_token: %s\ntargets:\n",
			cfgPath(), masked.Server, masked.Name, masked.Email, masked.GitHubToken)
		for _, k := range sortedKeys(masked.Targets) {
			t := masked.Targets[k]
			fmt.Printf("  %s: repo=%s workflow=%s ref=%s\n", k, t.Repo, t.Workflow, t.Ref)
		}
	case "set":
		if len(args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: ghactrl-cli config set <server|github_token|name|email> <value>")
			os.Exit(2)
		}
		switch args[1] {
		case "server":
			cfg.Server = args[2]
		case "github_token":
			cfg.GitHubToken = args[2]
		case "name":
			cfg.Name = args[2]
		case "email":
			cfg.Email = args[2]
		default:
			fmt.Fprintf(os.Stderr, "unknown key %q\n", args[1])
			os.Exit(2)
		}
		saveOrDie(cfg)
		fmt.Fprintf(os.Stderr, "set %s (saved to %s)\n", args[1], cfgPath())
	default:
		fmt.Fprintln(os.Stderr, "usage: ghactrl-cli config set <key> <value> | config show")
		os.Exit(2)
	}
}

// ---- target subcommand ------------------------------------------------------------------

func cmdTarget(cfg *config.Config, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: ghactrl-cli target add <alias> --repo R --workflow W [--ref main] | target ls")
		os.Exit(2)
	}
	switch args[0] {
	case "ls":
		for _, k := range sortedKeys(cfg.Targets) {
			t := cfg.Targets[k]
			fmt.Printf("%-16s repo=%s workflow=%s ref=%s os=%s\n", k, t.Repo, t.Workflow, t.Ref, t.OS)
		}
	case "add":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "target add needs an alias")
			os.Exit(2)
		}
		alias := args[1]
		fs := flag.NewFlagSet("target add", flag.ExitOnError)
		repo := fs.String("repo", "", "org/repo")
		workflow := fs.String("workflow", "", "workflow file")
		ref := fs.String("ref", "main", "git ref")
		osLabel := fs.String("os", "", "default runner label for this target (e.g. windows-latest)")
		fs.Parse(args[2:])
		if *repo == "" || *workflow == "" {
			fmt.Fprintln(os.Stderr, "target add needs --repo and --workflow")
			os.Exit(2)
		}
		cfg.Targets[alias] = config.Target{Repo: *repo, Workflow: *workflow, Ref: *ref, OS: *osLabel}
		saveOrDie(cfg)
		fmt.Fprintf(os.Stderr, "target %q saved (repo=%s workflow=%s ref=%s os=%s)\n", alias, *repo, *workflow, *ref, *osLabel)
	default:
		fmt.Fprintln(os.Stderr, "usage: ghactrl-cli target add <alias> ... | target ls")
		os.Exit(2)
	}
}

func saveOrDie(cfg *config.Config) {
	if err := cfg.Save(); err != nil {
		fmt.Fprintln(os.Stderr, "save config:", err)
		os.Exit(1)
	}
}

func sortedKeys(m map[string]config.Target) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// stringSlice is a flag.Value that can be repeated: --input a=1 --input b=2.
type stringSlice []string

func (s *stringSlice) String() string     { return strings.Join(*s, ",") }
func (s *stringSlice) Set(v string) error { *s = append(*s, v); return nil }
