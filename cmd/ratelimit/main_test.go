package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PjnSai/ratelimit/internal/config"
)

var testSecret = strings.Repeat("ab", 32)

const testRedisPassword = "redis-password-for-tests"

var shippedRules = filepath.Join("..", "..", "config", "rules.yaml")

func TestServeRefusesMissingSecret(t *testing.T) {
	t.Setenv("RATELIMIT_ENV", config.EnvLocal)
	t.Setenv("RULES_FILE", shippedRules)
	t.Setenv("IDENTITY_SECRET", "")

	err := run(context.Background(), []string{"serve"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "IDENTITY_SECRET") {
		t.Fatalf("error = %v, want an IDENTITY_SECRET error", err)
	}
}

func TestRunNeedsACommand(t *testing.T) {
	err := run(context.Background(), nil, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "usage:") {
		t.Fatalf("error = %v, want the usage text", err)
	}
}

func TestRunRejectsUnknownCommand(t *testing.T) {
	err := run(context.Background(), []string{"start"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), `unknown command "start"`) {
		t.Fatalf("error = %v, want unknown command", err)
	}
}

func TestServeRejectsExtraArguments(t *testing.T) {
	err := run(context.Background(), []string{"serve", "--port", "80"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "no arguments") {
		t.Fatalf("error = %v, want a no-arguments error", err)
	}
}

func TestServeRefusesBadRules(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.yaml")
	if err := os.WriteFile(path, []byte("defaults:\n  redis_timout: 50ms\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RATELIMIT_ENV", config.EnvLocal)
	t.Setenv("RULES_FILE", path)
	t.Setenv("IDENTITY_SECRET", testSecret)

	err := run(context.Background(), []string{"serve"}, &bytes.Buffer{})
	if !errors.Is(err, config.ErrBadYAML) {
		t.Fatalf("error = %v, want %v", err, config.ErrBadYAML)
	}
}

// syncBuffer lets a test read the logs while serve is still writing them.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// setServeEnv points serve at the upstream and a Redis that isn't there, so
// every rule fails its own way (open forwards, closed refuses) without Docker.
func setServeEnv(t *testing.T, env, rulesFile, upstream string) (listen, admin string) {
	t.Helper()
	listen, admin = freeAddr(t), freeAddr(t)
	t.Setenv("RATELIMIT_ENV", env)
	t.Setenv("RULES_FILE", rulesFile)
	t.Setenv("IDENTITY_SECRET", testSecret)
	t.Setenv("LISTEN_ADDR", listen)
	t.Setenv("ADMIN_ADDR", admin)
	t.Setenv("REDIS_ADDR", "127.0.0.1:1")
	t.Setenv("REDIS_PASSWORD", testRedisPassword)
	t.Setenv("UPSTREAM_URL", upstream)
	return listen, admin
}

type running struct {
	out    *syncBuffer
	cancel context.CancelFunc
	done   chan error
}

// startServe runs serve in the background and waits until it's listening.
func startServe(t *testing.T) *running {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{out: &syncBuffer{}, cancel: cancel, done: make(chan error, 1)}
	go func() { r.done <- run(ctx, []string{"serve"}, r.out) }()
	t.Cleanup(cancel)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(r.out.String(), `"msg":"listening"`) {
		select {
		case err := <-r.done:
			t.Fatalf("serve stopped early: %v\n%s", err, r.out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve didn't start: %s", r.out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	return r
}

// stop sends the shutdown signal and returns what serve returned.
func (r *running) stop(t *testing.T) error {
	t.Helper()
	r.cancel()
	return r.wait(t)
}

func (r *running) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("serve didn't stop")
		return nil
	}
}

type reply struct {
	status int
	body   string
	err    error
}

// fetch uses a new connection each time, so nothing is reused across a
// shutdown.
func fetch(target, clientIP string) reply {
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		return reply{err: err}
	}
	if clientIP != "" {
		req.Header.Set("X-Forwarded-For", clientIP)
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		return reply{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return reply{status: resp.StatusCode, body: string(body), err: err}
}

func TestServeRunsUntilStopped(t *testing.T) {
	for _, env := range []string{config.EnvLocal, config.EnvProduction} {
		t.Run(env, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "from upstream")
			}))
			t.Cleanup(upstream.Close)
			listen, admin := setServeEnv(t, env, shippedRules, upstream.URL)
			r := startServe(t)

			// Redis is down, so redirect fails open and reaches upstream.
			if got := fetch("http://"+listen+"/abc1234", "203.0.113.7"); got.err != nil || got.status != http.StatusOK || got.body != "from upstream" {
				t.Errorf("proxy reply = %+v, want 200 from upstream", got)
			}
			if got := fetch("http://"+listen+"/metrics", "203.0.113.7"); got.err != nil || got.status != http.StatusNotFound {
				t.Errorf("proxy /metrics = %+v, want 404", got)
			}
			if got := fetch("http://"+admin+"/healthz", ""); got.err != nil || got.status != http.StatusOK {
				t.Errorf("admin /healthz = %+v, want 200", got)
			}

			if err := r.stop(t); err != nil {
				t.Fatalf("serve returned %v after a normal stop", err)
			}
			logs := r.out.String()
			if !strings.Contains(logs, `"msg":"config loaded"`) || !strings.Contains(logs, `"env":"`+env+`"`) {
				t.Errorf("logs = %s, want a config loaded line for %s", logs, env)
			}
			for _, secret := range []string{testSecret, testRedisPassword} {
				if strings.Contains(logs, secret) {
					t.Errorf("logs show a secret: %s", logs)
				}
			}
		})
	}
}

// SPEC 6.6: on shutdown no new connections are accepted, and a request
// already in progress still gets its answer.
func TestServeFinishesInFlightRequests(t *testing.T) {
	started := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		time.Sleep(500 * time.Millisecond)
		_, _ = io.WriteString(w, "finished")
	}))
	t.Cleanup(upstream.Close)
	listen, _ := setServeEnv(t, config.EnvLocal, shippedRules, upstream.URL)
	r := startServe(t)

	replies := make(chan reply, 1)
	go func() { replies <- fetch("http://"+listen+"/abc1234", "203.0.113.7") }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("request never reached upstream")
	}
	r.cancel()
	time.Sleep(100 * time.Millisecond)
	if conn, err := net.DialTimeout("tcp", listen, 500*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Error("a new connection was accepted during shutdown")
	}
	if got := <-replies; got.err != nil || got.status != http.StatusOK || got.body != "finished" {
		t.Errorf("in-flight request got %+v, want 200 finished", got)
	}
	if err := r.wait(t); err != nil {
		t.Errorf("serve returned %v", err)
	}
}

func TestServeCutsOffAfterShutdownTimeout(t *testing.T) {
	data, err := os.ReadFile(shippedRules)
	if err != nil {
		t.Fatal(err)
	}
	const old = "    shutdown_timeout: 10s\n"
	if !bytes.Contains(data, []byte(old)) {
		t.Fatalf("rules.yaml has no %q", old)
	}
	rules := filepath.Join(t.TempDir(), "rules.yaml")
	if err := os.WriteFile(rules, bytes.Replace(data, []byte(old), []byte("    shutdown_timeout: 200ms\n"), 1), 0o600); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-time.After(5 * time.Second):
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(upstream.Close)
	listen, _ := setServeEnv(t, config.EnvLocal, rules, upstream.URL)
	r := startServe(t)

	go fetch("http://"+listen+"/abc1234", "203.0.113.7")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("request never reached upstream")
	}
	start := time.Now()
	err = r.stop(t)
	if err == nil || !strings.Contains(err.Error(), "cut off") {
		t.Errorf("serve returned %v, want a cut off error", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("shutdown took %v with a 200ms timeout", took)
	}
}

func TestServeRefusesTakenPort(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = taken.Close() })
	setServeEnv(t, config.EnvLocal, shippedRules, "http://127.0.0.1:1")
	t.Setenv("LISTEN_ADDR", taken.Addr().String())

	err = run(context.Background(), []string{"serve"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "LISTEN_ADDR") {
		t.Fatalf("error = %v, want a LISTEN_ADDR error", err)
	}
}

func TestServeNeedsAddresses(t *testing.T) {
	setServeEnv(t, config.EnvLocal, shippedRules, "http://127.0.0.1:1")
	t.Setenv("UPSTREAM_URL", "")

	err := run(context.Background(), []string{"serve"}, &bytes.Buffer{})
	if !errors.Is(err, config.ErrMissingSetting) || !strings.Contains(err.Error(), "UPSTREAM_URL") {
		t.Fatalf("error = %v, want UPSTREAM_URL %v", err, config.ErrMissingSetting)
	}
}

func TestServerErrorLogHidesDetails(t *testing.T) {
	var buf bytes.Buffer
	l := log.New(serverErrors{slog.New(slog.NewJSONHandler(&buf, nil))}, "", 0)
	l.Printf("http: panic serving 203.0.113.7:4444: boom")
	if !strings.Contains(buf.String(), "http server error") || strings.Contains(buf.String(), "203.0.113.7") {
		t.Errorf("log = %s, want only that an error happened", buf.String())
	}
}
