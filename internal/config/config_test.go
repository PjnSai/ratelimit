package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PjnSai/ratelimit/internal/identity"
)

// testSecret is 32 bytes of 0xab written as hex.
var testSecret = strings.Repeat("ab", identity.MinSecretBytes)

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
	cfg, err := load(fakeEnv(map[string]string{"RATELIMIT_ENV": EnvLocal, "IDENTITY_SECRET": testSecret}))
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
		cfg, err := load(fakeEnv(map[string]string{"RATELIMIT_ENV": env, "RULES_FILE": rules, "IDENTITY_SECRET": testSecret}))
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
		"RATELIMIT_ENV":   EnvLocal,
		"RULES_FILE":      filepath.Join(t.TempDir(), "nope.yaml"),
		"IDENTITY_SECRET": testSecret,
	}))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error = %v, want a not-exist error", err)
	}
}

func TestLoadErrorNamesTheFile(t *testing.T) {
	rules := writeRules(t, strings.Replace(validRules, "fail: closed", "fail: maybe", 1))
	_, err := load(fakeEnv(map[string]string{"RATELIMIT_ENV": EnvLocal, "RULES_FILE": rules, "IDENTITY_SECRET": testSecret}))
	if !errors.Is(err, ErrBadFailMode) {
		t.Fatalf("error = %v, want %v", err, ErrBadFailMode)
	}
	if !strings.Contains(err.Error(), rules) {
		t.Errorf("error %q does not name the file %s", err, rules)
	}
}

func TestLoadNeedsAnIdentitySecret(t *testing.T) {
	rules := writeRules(t, validRules)
	for _, secret := range []string{"", "change-me", testSecret[:62], "zz" + testSecret[2:]} {
		_, err := load(fakeEnv(map[string]string{"RATELIMIT_ENV": EnvLocal, "RULES_FILE": rules, "IDENTITY_SECRET": secret}))
		if !errors.Is(err, identity.ErrBadSecret) {
			t.Errorf("secret of %d chars: error = %v, want %v", len(secret), err, identity.ErrBadSecret)
			continue
		}
		if !strings.Contains(err.Error(), "IDENTITY_SECRET") {
			t.Errorf("error %q doesn't name IDENTITY_SECRET", err)
		}
		if secret != "" && strings.Contains(err.Error(), secret) {
			t.Errorf("error %q shows the secret", err)
		}
	}
}

func TestLoadBuildsTheHasherFromTheSecret(t *testing.T) {
	rules := writeRules(t, validRules)
	cfg, err := load(fakeEnv(map[string]string{"RATELIMIT_ENV": EnvLocal, "RULES_FILE": rules, "IDENTITY_SECRET": testSecret}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	want, err := identity.NewHasher(testSecret)
	if err != nil {
		t.Fatal(err)
	}
	addr := netip.MustParseAddr("203.0.113.7")
	got, err := cfg.Hasher.Key(addr)
	if err != nil {
		t.Fatalf("Key: %v", err)
	}
	if w, _ := want.Key(addr); got != w {
		t.Errorf("Key = %s, want %s from the same secret", got, w)
	}
}

func TestConfigNeverPrintsTheSecret(t *testing.T) {
	rules := writeRules(t, validRules)
	cfg, err := load(fakeEnv(map[string]string{"RATELIMIT_ENV": EnvLocal, "RULES_FILE": rules, "IDENTITY_SECRET": testSecret}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	for _, format := range []string{"%v", "%+v", "%#v"} {
		if out := fmt.Sprintf(format, cfg); strings.Contains(out, testSecret) || strings.Contains(out, "171 171") {
			t.Errorf("Sprintf(%q) shows the secret", format)
		}
	}
}
