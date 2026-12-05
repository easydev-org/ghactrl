// Package config is the CLI's persisted settings: server, GitHub token, a default identity, and named
// targets (repo + workflow + ref). COMMAND-LINE FLAGS OVERRIDE these at run time; the file is the
// default. Location: os.UserConfigDir()/ghactrl/config (Linux ~/.config/ghactrl/config).
package config

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"
)

type Target struct {
	Repo     string `toml:"repo"`
	Workflow string `toml:"workflow"`
	Ref      string `toml:"ref"`
	OS       string `toml:"os"` // optional default runner label for a console target
}

type Config struct {
	Server      string            `toml:"server"`
	GitHubToken string            `toml:"github_token"`
	Name        string            `toml:"name"`
	Email       string            `toml:"email"`
	Targets     map[string]Target `toml:"targets"`
}

func path() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "ghactrl", "config"), nil
}

// Path is the config file path (for messages).
func Path() string { p, _ := path(); return p }

// Load reads the config file. A missing file is not an error: it returns an empty Config so first-run
// commands still work.
func Load() (*Config, error) {
	c := &Config{Targets: map[string]Target{}}
	p, err := path()
	if err != nil {
		return c, err
	}
	if _, err := os.Stat(p); os.IsNotExist(err) {
		return c, nil
	}
	if _, err := toml.DecodeFile(p, c); err != nil {
		return c, fmt.Errorf("parse %s: %w", p, err)
	}
	if c.Targets == nil {
		c.Targets = map[string]Target{}
	}
	return c, nil
}

// Save writes the config back (0600: it holds a token).
func (c *Config) Save() error {
	p, err := path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	return toml.NewEncoder(f).Encode(c)
}
