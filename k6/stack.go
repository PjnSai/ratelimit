package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	project       = "ratelimit-k6"
	rulesFile     = "k6/rules.yaml"
	highRulesFile = "k6/rules-high.yaml"
)

type stack struct {
	dir       string
	overrides []string // extra Compose files
}

// withStack starts a copy of the stack that uses these rules, calls fn and
// removes the copy again.
func withStack(ctx context.Context, rules string, fn func(*stack) error, overrides ...string) (err error) {
	dir, err := os.MkdirTemp("", project+"-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	s := &stack{dir: dir, overrides: overrides}
	if err := s.writeFiles(rules); err != nil {
		return err
	}

	if err := s.remove(ctx); err != nil {
		return fmt.Errorf("clearing the last run (is Docker running?): %w", err)
	}
	// Ctrl+C cancels ctx, and the copy still has to go.
	defer func() { err = errors.Join(err, s.remove(context.WithoutCancel(ctx))) }()
	fmt.Fprintln(os.Stderr, "Starting a copy of the stack")
	if _, err := s.compose(ctx, 8*time.Minute, "up", "-d", "--build", "--wait", "--wait-timeout", "120"); err != nil {
		logs, _ := s.compose(ctx, time.Minute, "logs", "--no-color", "--tail", "20")
		return fmt.Errorf("starting the stack: %w\n%s", err, logs)
	}
	return fn(s)
}

func (s *stack) writeFiles(rules string) error {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	files := map[string]string{
		"identity_secret": hex.EncodeToString(key),
		"redis_password":  rand.Text(),
		"rules.yaml":      rules,
	}
	for name, data := range files {
		// The containers read these as other users, so on Linux they have to
		// be world-readable. The folder itself is closed to other accounts.
		if err := os.WriteFile(filepath.Join(s.dir, name), []byte(data), 0o644); err != nil { //nolint:gosec // see above
			return err
		}
	}
	return nil
}

// limitRules returns rules.yaml with every algorithm allowing limit requests
// per period.
func limitRules(limit int, period time.Duration) (string, error) {
	rules, err := os.ReadFile(rulesFile)
	fill := strings.NewReplacer(": LIMIT", ": "+strconv.Itoa(limit), ": PERIOD", ": "+period.String())
	return fill.Replace(string(rules)), err
}

func clean(ctx context.Context, _ bool) (string, error) {
	return "", (&stack{}).remove(ctx)
}

func (s *stack) remove(ctx context.Context) error {
	_, err := s.compose(ctx, 2*time.Minute, "--profile", "k6", "down", "--volumes", "--remove-orphans", "--timeout", "5")
	return err
}

// compose runs docker compose on the copy and returns its stdout.
func (s *stack) compose(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	base := []string{
		"compose", "--progress", "quiet", "-p", project,
		"-f", "docker-compose.yml", "-f", "k6/compose.yml",
	}
	for _, f := range s.overrides {
		base = append(base, "-f", f)
	}
	// Set here so nothing from the shell or an env file reaches the copy.
	return docker(ctx, append(base, args...),
		"RATELIMIT_ENV=local",
		"NGINX_LOG_IP=off",
		"STACK_DIR="+filepath.ToSlash(s.dir),
	)
}

func docker(ctx context.Context, args []string, env ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...) //nolint:gosec // arguments come from this package
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return stdout.String(), fmt.Errorf("docker %s: %w\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String(), nil
}

// redis runs one redis-cli command.
func (s *stack) redis(ctx context.Context, args ...string) (string, error) {
	base := []string{
		"exec", "-T", "redis", "sh", "-c",
		`REDISCLI_AUTH="$(cat /run/secrets/redis_password)" exec redis-cli "$@"`, "sh",
	}
	out, err := s.compose(ctx, time.Minute, append(base, args...)...)
	return strings.TrimSpace(out), err
}

// k6 runs one script and returns its measurements.
func (s *stack) k6(ctx context.Context, script string, env ...string) ([]point, error) {
	args := []string{"run", "--rm", "-T", "--no-deps"}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	args = append(args, "k6", "run", "--quiet", "--summary-mode", "disabled", "--out", "json=-", "/scripts/"+script)
	out, err := s.compose(ctx, 5*time.Minute, args...)
	if err != nil {
		return nil, err
	}
	return readPoints(strings.NewReader(out))
}
