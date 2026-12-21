// Package config loads the rules file and the settings that come from
// environment variables.
package config

import (
	"errors"
	"fmt"
	"os"

	"github.com/PjnSai/ratelimit/internal/identity"
)

const (
	EnvLocal      = "local"
	EnvProduction = "production"

	DefaultRulesFile = "config/rules.yaml"
)

// ErrBadEnv is returned when RATELIMIT_ENV is missing or not a known value.
// There's no default: picking the wrong one would quietly change every limit.
var ErrBadEnv = errors.New(`RATELIMIT_ENV must be set to "local" or "production"`)

type Config struct {
	Env       string
	RulesFile string
	Settings  Settings
	// Hasher holds the IDENTITY_SECRET. The raw secret isn't kept anywhere
	// else, so logging the config can't leak it.
	Hasher *identity.Hasher
}

func Load() (Config, error) {
	return load(os.Getenv)
}

func load(getenv func(string) string) (Config, error) {
	cfg := Config{
		Env:       getenv("RATELIMIT_ENV"),
		RulesFile: getenv("RULES_FILE"),
	}
	if cfg.Env != EnvLocal && cfg.Env != EnvProduction {
		return Config{}, fmt.Errorf("%w, got %q", ErrBadEnv, cfg.Env)
	}
	idSecret, err := secret(getenv, "IDENTITY_SECRET")
	if err != nil {
		return Config{}, err
	}
	hasher, err := identity.NewHasher(idSecret)
	if err != nil {
		return Config{}, fmt.Errorf("IDENTITY_SECRET %w", err)
	}
	cfg.Hasher = hasher

	if cfg.RulesFile == "" {
		cfg.RulesFile = DefaultRulesFile
	}

	data, err := os.ReadFile(cfg.RulesFile) //nolint:gosec // path comes from the operator's own RULES_FILE setting
	if err != nil {
		return Config{}, fmt.Errorf("reading rules file: %w", err)
	}
	cfg.Settings, err = parseRules(data, cfg.Env)
	if err != nil {
		return Config{}, fmt.Errorf("rules file %s: %w", cfg.RulesFile, err)
	}
	return cfg, nil
}
