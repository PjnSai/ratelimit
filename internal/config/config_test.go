package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeEnv(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

func writeRules(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rules.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadNeedsAnEnvironment(t *testing.T) {
	rules := writeRules(t, validRules)
	for _, env := range []string{"", "staging", "Production"} {
		_, err := load(fakeEnv(map[string]string{"RATELIMIT_ENV": env, "RULES_FILE": rules}))
		if !errors.Is(err, ErrBadEnv) {
			t.Errorf("RATELIMIT_ENV=%q: error = %v, want %v", env, err, ErrBadEnv)
		}
	}
}

func TestLoadUsesShippedFileByDefault(t *testing.T) {
	t.Chdir(filepath.Join("..", ".."))
	cfg, err := load(fakeEnv(map[string]string{"RATELIMIT_ENV": EnvLocal}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.RulesFile != DefaultRulesFile {
		t.Errorf("RulesFile = %q, want %q", cfg.RulesFile, DefaultRulesFile)
	}
}

func TestLoadPicksTheEnvironmentsValues(t *testing.T) {
	rules := writeRules(t, validRules)
	for env, wantBurst := range map[string]int{EnvLocal: 10, EnvProduction: 3} {
		cfg, err := load(fakeEnv(map[string]string{"RATELIMIT_ENV": env, "RULES_FILE": rules}))
		if err != nil {
			t.Fatalf("%s: %v", env, err)
		}
		if cfg.Env != env {
			t.Errorf("Env = %q, want %q", cfg.Env, env)
		}
		if got := cfg.Settings.Rules["create"].Burst; got != wantBurst {
			t.Errorf("%s: create burst = %d, want %d", env, got, wantBurst)
		}
	}
}

func TestLoadMissingFile(t *testing.T) {
	_, err := load(fakeEnv(map[string]string{
		"RATELIMIT_ENV": EnvLocal,
		"RULES_FILE":    filepath.Join(t.TempDir(), "nope.yaml"),
	}))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error = %v, want a not-exist error", err)
	}
}

func TestLoadErrorNamesTheFile(t *testing.T) {
	rules := writeRules(t, strings.Replace(validRules, "fail: closed", "fail: maybe", 1))
	_, err := load(fakeEnv(map[string]string{"RATELIMIT_ENV": EnvLocal, "RULES_FILE": rules}))
	if !errors.Is(err, ErrBadFailMode) {
		t.Fatalf("error = %v, want %v", err, ErrBadFailMode)
	}
	if !strings.Contains(err.Error(), rules) {
		t.Errorf("error %q does not name the file %s", err, rules)
	}
}
