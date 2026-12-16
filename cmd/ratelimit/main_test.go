package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PjnSai/ratelimit/internal/config"
)

func TestRunNeedsACommand(t *testing.T) {
	err := run(nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "usage:") {
		t.Fatalf("error = %v, want the usage text", err)
	}
}

func TestRunRejectsUnknownCommand(t *testing.T) {
	err := run([]string{"start"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), `unknown command "start"`) {
		t.Fatalf("error = %v, want unknown command", err)
	}
}

func TestServeRejectsExtraArguments(t *testing.T) {
	err := run([]string{"serve", "--port", "80"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "no arguments") {
		t.Fatalf("error = %v, want a no-arguments error", err)
	}
}

func TestServeLoadsShippedRules(t *testing.T) {
	for _, env := range []string{config.EnvLocal, config.EnvProduction} {
		t.Run(env, func(t *testing.T) {
			t.Setenv("RATELIMIT_ENV", env)
			t.Setenv("RULES_FILE", filepath.Join("..", "..", "config", "rules.yaml"))

			var out bytes.Buffer
			if err := run([]string{"serve"}, &out); err != nil {
				t.Fatalf("serve: %v", err)
			}
			if !strings.Contains(out.String(), `"msg":"config loaded"`) || !strings.Contains(out.String(), `"env":"`+env+`"`) {
				t.Errorf("log = %s, want a config loaded line for %s", out.String(), env)
			}
		})
	}
}

func TestServeRefusesBadRules(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.yaml")
	if err := os.WriteFile(path, []byte("defaults:\n  redis_timout: 50ms\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RATELIMIT_ENV", config.EnvLocal)
	t.Setenv("RULES_FILE", path)

	err := run([]string{"serve"}, &bytes.Buffer{})
	if !errors.Is(err, config.ErrBadYAML) {
		t.Fatalf("error = %v, want %v", err, config.ErrBadYAML)
	}
}
