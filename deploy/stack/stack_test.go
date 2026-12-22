//go:build stack

// Package stack runs a separate copy of the whole Compose stack and tests it
// from outside. It needs Docker, so it only runs when asked for:
//
//	go test -tags stack ./deploy/stack
//
// The copy has its own project name, networks, ports and secrets, so it can
// run next to the normal stack. An interrupted run leaves containers behind
// until the next one, or until: docker compose -p ratelimit-test down -v
package stack

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const project = "ratelimit-test"

var (
	stackDir       string
	identitySecret string
	redisPassword  string
)

func TestMain(m *testing.M) {
	code, err := runStack(m)
	if err != nil {
		log.Print(err)
		code = 1
	}
	os.Exit(code)
}

func runStack(m *testing.M) (code int, err error) {
	stackDir, err = os.MkdirTemp("", project+"-")
	if err != nil {
		return 1, err
	}
	defer func() { _ = os.RemoveAll(stackDir) }()
	if err := writeStackFiles(); err != nil {
		return 1, err
	}

	// Left over from an interrupted run, maybe with a limiter still paused.
	if err := removeStack(); err != nil {
		return 1, fmt.Errorf("clearing the last run (is Docker running?): %w", err)
	}
	defer func() { err = errors.Join(err, removeStack()) }()
	if _, err := compose(8*time.Minute, "up", "-d", "--build", "--wait", "--wait-timeout", "120"); err != nil {
		logs, _ := compose(time.Minute, "logs", "--no-color", "--tail", "20")
		return 1, fmt.Errorf("starting the stack: %w\n%s", err, logs)
	}
	return m.Run(), nil
}

func writeStackFiles() error {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	identitySecret = hex.EncodeToString(key)
	redisPassword = rand.Text()

	conf, err := os.ReadFile("../nginx/nginx.conf")
	if err != nil {
		return err
	}
	replaces := []byte("X-Forwarded-For $remote_addr;")
	if bytes.Count(conf, replaces) != 1 {
		return fmt.Errorf("nginx.conf doesn't have exactly one %q", replaces)
	}
	appends := []byte("X-Forwarded-For $proxy_add_x_forwarded_for;")

	files := map[string][]byte{
		"identity_secret":   []byte(identitySecret),
		"redis_password":    []byte(redisPassword),
		"nginx-append.conf": bytes.Replace(conf, replaces, appends, 1),
	}
	for name, data := range files {
		// The containers read these as other users, so on Linux they have to
		// be world-readable. The folder itself is closed to other accounts.
		if err := os.WriteFile(filepath.Join(stackDir, name), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func removeStack() error {
	// Fails when nothing is paused, which is the usual case.
	_, _ = compose(time.Minute, "unpause")
	_, err := compose(2*time.Minute, "down", "--volumes", "--remove-orphans", "--timeout", "5")
	return err
}

// compose runs docker compose on the test copy and returns its stdout.
func compose(timeout time.Duration, args ...string) (string, error) {
	base := []string{
		"compose", "--progress", "quiet", "-p", project,
		"-f", "../../docker-compose.yml", "-f", "compose.yml",
	}
	return docker(timeout, append(base, args...)...)
}

func docker(timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	// Set here so nothing from the shell or an env file reaches the copy.
	cmd.Env = append(os.Environ(),
		"RATELIMIT_ENV=local",
		"NGINX_LOG_IP=off",
		"STACK_DIR="+filepath.ToSlash(stackDir),
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("docker %s: %w\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String(), nil
}

func mustCompose(t *testing.T, args ...string) string {
	t.Helper()
	out, err := compose(time.Minute, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// fresh starts a test with both limiters taking requests and every client on
// a full allowance.
func fresh(t *testing.T) {
	t.Helper()
	waitForBoth(t)
	mustCompose(t, "exec", "-T", "redis", "sh", "-c",
		`REDISCLI_AUTH="$(cat /run/secrets/redis_password)" redis-cli flushall`)
}

// waitForBoth returns once NGINX is sharing requests between both limiters
// with no retries.
func waitForBoth(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(40 * time.Second)
	for {
		mark := len(nginxLog(t))
		for range 4 {
			_ = get("/")
		}
		seen := map[string]bool{}
		clean := true
		for _, e := range newEntries(t, mark, 4) {
			seen[e.Upstream] = true
			clean = clean && e.Attempts == "200"
		}
		if clean && len(seen) == 2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("NGINX isn't using both limiters: %v", seen)
		}
		time.Sleep(time.Second)
	}
}

type reply struct {
	status int
	body   string
	took   time.Duration
	err    error
}

func (r reply) String() string {
	return fmt.Sprintf("status %d after %s, body %q, error %v", r.status, r.took.Round(time.Millisecond), r.body, r.err)
}

var nginxAddr string

// request goes through the published port, as from the PC.
func request(method, path string) reply {
	if nginxAddr == "" {
		out, err := compose(time.Minute, "port", "nginx", "8080")
		if err != nil {
			return reply{err: err}
		}
		nginxAddr = strings.TrimSpace(out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://"+nginxAddr+path, nil)
	if err != nil {
		return reply{err: err}
	}
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return reply{err: err, took: time.Since(start)}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, string(body), time.Since(start), err}
}

func get(path string) reply { return request(http.MethodGet, path) }

// curl runs inside a client container, so the request has that container's
// address.
func curl(client string, args ...string) (string, error) {
	base := []string{"exec", "-T", client, "curl", "-sS", "--max-time", "20"}
	return compose(time.Minute, append(base, args...)...)
}

func mustCurl(t *testing.T, client string, args ...string) string {
	t.Helper()
	out, err := curl(client, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// createLinks sends n create requests from a client and returns the statuses.
func createLinks(t *testing.T, client, host string, n int, args ...string) []string {
	t.Helper()
	args = append(args, "-X", "POST", "-o", "/dev/null", "-w", `%{http_code}\n`,
		fmt.Sprintf("http://%s:8080/api/v1/links?n=[1-%d]", host, n))
	return strings.Fields(mustCurl(t, client, args...))
}

type logEntry struct {
	Status    string `json:"status"`
	Seconds   string `json:"seconds"`
	Upstream  string `json:"upstream"`
	Attempts  string `json:"attempts"`
	RequestID string `json:"request_id"`
}

// nginxLog returns every request NGINX has logged. With a retry, Upstream and
// Attempts hold two entries.
func nginxLog(t *testing.T) []logEntry {
	t.Helper()
	var out []logEntry
	for line := range strings.Lines(mustCompose(t, "logs", "--no-color", "--no-log-prefix", "nginx")) {
		var e logEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("NGINX log line %q: %v", line, err)
		}
		out = append(out, e)
	}
	return out
}

// newEntries waits for at least n requests logged after mark, because Docker
// can be a moment behind.
func newEntries(t *testing.T, mark, n int) []logEntry {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		entries := nginxLog(t)[mark:]
		if len(entries) >= n {
			return entries
		}
		if time.Now().After(deadline) {
			t.Fatalf("NGINX logged %d requests, want at least %d", len(entries), n)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func containerID(t *testing.T, service string) string {
	t.Helper()
	id := strings.TrimSpace(mustCompose(t, "ps", "-a", "-q", service))
	if id == "" {
		t.Fatalf("no container for %s", service)
	}
	return id
}

// address returns a container's IP on its first network.
func address(t *testing.T, service string) string {
	t.Helper()
	out, err := docker(time.Minute, "inspect", "-f",
		`{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}`, containerID(t, service))
	if err != nil {
		t.Fatal(err)
	}
	ips := strings.Fields(out)
	if len(ips) == 0 {
		t.Fatalf("%s has no address", service)
	}
	return ips[0]
}
