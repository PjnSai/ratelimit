package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSecret(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSecretFromValue(t *testing.T) {
	got, err := secret(fakeEnv(map[string]string{"S": "plain-value"}), "S")
	if err != nil || got != "plain-value" {
		t.Fatalf("secret = %q, %v; want plain-value", got, err)
	}
}

func TestSecretNeitherSet(t *testing.T) {
	got, err := secret(fakeEnv(nil), "S")
	if err != nil || got != "" {
		t.Fatalf("secret = %q, %v; want empty and no error", got, err)
	}
}

func TestSecretFromFile(t *testing.T) {
	for _, content := range []string{"from-file", "from-file\n", "from-file\r\n", "from-file\n\n"} {
		path := writeSecret(t, content)
		got, err := secret(fakeEnv(map[string]string{"S_FILE": path}), "S")
		if err != nil || got != "from-file" {
			t.Errorf("file %q: secret = %q, %v; want from-file", content, got, err)
		}
	}
}

func TestSecretKeepsInnerAndLeadingCharacters(t *testing.T) {
	path := writeSecret(t, " a\nb ")
	got, err := secret(fakeEnv(map[string]string{"S_FILE": path}), "S")
	if err != nil || got != " a\nb " {
		t.Fatalf("secret = %q, %v; want only trailing line endings removed", got, err)
	}
}

func TestSecretRefusesBothSet(t *testing.T) {
	path := writeSecret(t, "from-file")
	got, err := secret(fakeEnv(map[string]string{"S": "plain-value", "S_FILE": path}), "S")
	if !errors.Is(err, ErrSecretSetTwice) {
		t.Fatalf("error = %v, want %v", err, ErrSecretSetTwice)
	}
	if got != "" || strings.Contains(err.Error(), "plain-value") || strings.Contains(err.Error(), "from-file") {
		t.Errorf("value leaked: secret = %q, error = %v", got, err)
	}
}

func TestSecretFileProblems(t *testing.T) {
	big := strings.Repeat("x", maxSecretFileBytes+1)
	cases := map[string]struct {
		path string
		want error
	}{
		"missing":   {filepath.Join(t.TempDir(), "nope"), fs.ErrNotExist},
		"empty":     {writeSecret(t, ""), ErrSecretFileEmpty},
		"only eol":  {writeSecret(t, "\r\n"), ErrSecretFileEmpty},
		"too large": {writeSecret(t, big), ErrSecretFileTooLarge},
		"directory": {t.TempDir(), nil},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := secret(fakeEnv(map[string]string{"S_FILE": c.path}), "S")
			if err == nil {
				t.Fatalf("no error, got %q", got)
			}
			if c.want != nil && !errors.Is(err, c.want) {
				t.Errorf("error = %v, want %v", err, c.want)
			}
			if !strings.HasPrefix(err.Error(), "S_FILE") || !strings.Contains(err.Error(), c.path) {
				t.Errorf("error %q should name S_FILE and the path", err)
			}
			if strings.Contains(err.Error(), "xxxx") {
				t.Error("error shows the file's contents")
			}
		})
	}
}

func TestSecretAtTheSizeLimit(t *testing.T) {
	path := writeSecret(t, strings.Repeat("x", maxSecretFileBytes)+"\n")
	if _, err := secret(fakeEnv(map[string]string{"S_FILE": path}), "S"); !errors.Is(err, ErrSecretFileTooLarge) {
		t.Errorf("limit plus a newline: error = %v, want %v", err, ErrSecretFileTooLarge)
	}
	path = writeSecret(t, strings.Repeat("x", maxSecretFileBytes))
	if _, err := secret(fakeEnv(map[string]string{"S_FILE": path}), "S"); err != nil {
		t.Errorf("exactly at the limit: %v", err)
	}
}

func TestLoadReadsIdentitySecretFile(t *testing.T) {
	rules := writeRules(t, validRules)
	env := map[string]string{"RATELIMIT_ENV": EnvLocal, "RULES_FILE": rules, "IDENTITY_SECRET_FILE": writeSecret(t, testSecret+"\n")}
	if _, err := load(fakeEnv(env)); err != nil {
		t.Fatalf("load: %v", err)
	}

	env["IDENTITY_SECRET"] = testSecret
	if _, err := load(fakeEnv(env)); !errors.Is(err, ErrSecretSetTwice) {
		t.Errorf("both set: error = %v, want %v", err, ErrSecretSetTwice)
	}
}

func TestLoadChecksIdentitySecretFromFile(t *testing.T) {
	rules := writeRules(t, validRules)
	short := strings.Repeat("ab", 8)
	_, err := load(fakeEnv(map[string]string{"RATELIMIT_ENV": EnvLocal, "RULES_FILE": rules, "IDENTITY_SECRET_FILE": writeSecret(t, short)}))
	if err == nil || !strings.Contains(err.Error(), "IDENTITY_SECRET") {
		t.Fatalf("short secret in file: error = %v, want an IDENTITY_SECRET error", err)
	}
	if strings.Contains(err.Error(), short) {
		t.Errorf("error shows the secret: %v", err)
	}
}

func TestLoadAddressesReadsRedisPasswordFile(t *testing.T) {
	path := writeSecret(t, testRedisPassword+"\n")
	a, err := loadAddresses(addrEnvWith(map[string]string{"REDIS_PASSWORD": "", "REDIS_PASSWORD_FILE": path}))
	if err != nil {
		t.Fatalf("loadAddresses: %v", err)
	}
	if got := a.RedisOptions().Password; got != testRedisPassword {
		t.Errorf("password from file = %q, want %q", got, testRedisPassword)
	}

	_, err = loadAddresses(addrEnvWith(map[string]string{"REDIS_PASSWORD_FILE": path}))
	if !errors.Is(err, ErrSecretSetTwice) {
		t.Errorf("both set: error = %v, want %v", err, ErrSecretSetTwice)
	}
}

func TestLoadAddressesChecksRedisPasswordFromFile(t *testing.T) {
	short := "short-pw"
	_, err := loadAddresses(addrEnvWith(map[string]string{"REDIS_PASSWORD": "", "REDIS_PASSWORD_FILE": writeSecret(t, short)}))
	if !errors.Is(err, ErrBadRedisPassword) {
		t.Fatalf("error = %v, want %v", err, ErrBadRedisPassword)
	}
	if strings.Contains(err.Error(), short) {
		t.Errorf("error shows the password: %v", err)
	}
}

func TestLoadAddressesReportsSecretFileWithOtherProblems(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	_, err := loadAddresses(addrEnvWith(map[string]string{"REDIS_PASSWORD": "", "REDIS_PASSWORD_FILE": missing, "LISTEN_ADDR": ""}))
	if !errors.Is(err, fs.ErrNotExist) || !errors.Is(err, ErrMissingSetting) {
		t.Fatalf("error = %v, want both the file error and the missing LISTEN_ADDR", err)
	}
}
