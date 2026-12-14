// Package config holds the serve command's runtime configuration.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
)

// Defaults for the serve command. Addr binds loopback only: v0 has no
// accounts, so the deployment must never be exposed beyond localhost by
// accident.
const (
	DefaultAddr    = "127.0.0.1:7331"
	DefaultDataDir = "./data"
	// DefaultEnvFile is the dotenv file serve loads from the working
	// directory when --env-file is not given.
	DefaultEnvFile = ".env"
)

// Config is the resolved serve configuration.
type Config struct {
	// Addr is the HTTP listen address (host:port).
	Addr string
	// DataDir is the directory holding the SQLite database.
	DataDir string
	// EnvFile names the dotenv file to load into the environment at
	// startup. Empty means DefaultEnvFile in the working directory; a
	// missing default file is fine, a missing explicit file is not.
	EnvFile string
}

// Parse resolves a Config from CLI flag args. Flag usage and error messages
// are written to out. flag.ErrHelp is returned for -h/--help after usage has
// been printed, so callers can exit cleanly.
func Parse(args []string, out io.Writer) (Config, error) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(out)
	var cfg Config
	fs.StringVar(&cfg.Addr, "addr", DefaultAddr, "listen address (host:port)")
	fs.StringVar(&cfg.DataDir, "data-dir", DefaultDataDir, "directory for the SQLite database")
	fs.StringVar(&cfg.EnvFile, "env-file", "", "dotenv file to load into the environment (default: .env in the working directory)")
	if err := fs.Parse(args); err != nil {
		return Config{}, fmt.Errorf("serve flags: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// validate rejects values the server cannot use, with readable messages
// rather than cryptic failures at listen time.
func (c Config) validate() error {
	if c.Addr == "" {
		return errors.New("--addr must not be empty")
	}
	if c.DataDir == "" {
		return errors.New("--data-dir must not be empty")
	}
	return nil
}
