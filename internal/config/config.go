// Package config loads the rules file and the settings that come from
// environment variables.
package config

import (
	"errors"
	"fmt"
	"os"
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
