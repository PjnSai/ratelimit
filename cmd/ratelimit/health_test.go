package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PjnSai/ratelimit/internal/config"
)

func runHealth(args ...string) (string, error) {
	var out bytes.Buffer
	err := run(context.Background(), append([]string{"health"}, args...), &out)
	return out.String(), err
}

// setHealthEnv sets the two addresses and clears everything else, so a health
// check that needs Redis or a secret fails.
func setHealthEnv(t *testing.T, listen, admin string) {
	t.Helper()
	for _, name := range []string{"RATELIMIT_ENV", "RULES_FILE", "IDENTITY_SECRET", "IDENTITY_SECRET_FILE",
		"REDIS_ADDR", "REDIS_PASSWORD", "REDIS_PASSWORD_FILE", "UPSTREAM_URL"} {
		t.Setenv(name, "")
	}
	t.Setenv("LISTEN_ADDR", listen)
	t.Setenv("ADMIN_ADDR", admin)
}

func openPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l.Addr().String()
}

func adminServer(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

// Redis isn't there (setServeEnv), and the instance still counts as healthy.
func TestHealthOfARunningInstance(t *testing.T) {
	listen, admin := setServeEnv(t, config.EnvLocal, shippedRules, "http://127.0.0.1:1")
	r := startServe(t)

	setHealthEnv(t, listen, admin)
	out, err := runHealth()
	if err != nil || out != "healthy\n" {
		t.Errorf("health = %q, %v; want healthy", out, err)
	}

	if err := r.stop(t); err != nil {
		t.Fatal(err)
	}
	if _, err := runHealth(); err == nil {
		t.Error("a stopped instance is reported as healthy")
	}
}

func TestHealthNeedsBothPorts(t *testing.T) {
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	cases := map[string]struct {
		listen, admin string
		want, wantNot string
	}{
		"visitor port closed": {freeAddr(t), adminServer(t, ok), "visitor port", "admin port"},
		"admin port closed":   {openPort(t), freeAddr(t), "admin port", "visitor port"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			setHealthEnv(t, c.listen, c.admin)
			out, err := runHealth()
			if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), c.wantNot) {
				t.Errorf("error = %v, want one about the %s only", err, c.want)
			}
			if out != "" {
				t.Errorf("printed %q for an unhealthy instance", out)
			}
		})
	}
}

func TestHealthNeeds200FromHealthz(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"error": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"redirect to a page that works": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				http.Redirect(w, r, "/ok", http.StatusFound)
			}
		},
		"other paths only": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				http.NotFound(w, r)
			}
		},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			setHealthEnv(t, openPort(t), adminServer(t, h))
			if _, err := runHealth(); err == nil || !strings.Contains(err.Error(), "/healthz returned") {
				t.Errorf("error = %v, want one about the status", err)
			}
		})
	}
}

// Docker kills the command after its own timeout, so health has to give up
// first.
func TestHealthGivesUpOnAHungInstance(t *testing.T) {
	hung := adminServer(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	setHealthEnv(t, openPort(t), hung)
	start := time.Now()
	_, err := runHealth()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want a timeout", err)
	}
	if took := time.Since(start); took > healthTimeout+time.Second {
		t.Errorf("took %v, want about %v", took, healthTimeout)
	}
}

func TestHealthNeedsTheAddresses(t *testing.T) {
	setHealthEnv(t, "", "")
	_, err := runHealth()
	if !errors.Is(err, config.ErrMissingSetting) {
		t.Errorf("error = %v, want %v", err, config.ErrMissingSetting)
	}
}

func TestHealthTakesNoArguments(t *testing.T) {
	if _, err := runHealth("--verbose"); err == nil || !strings.Contains(err.Error(), "no arguments") {
		t.Errorf("error = %v, want a no-arguments error", err)
	}
}

func TestLocalAddr(t *testing.T) {
	tests := map[string]string{
		":8080":          "127.0.0.1:8080",
		"0.0.0.0:8080":   "127.0.0.1:8080",
		"[::]:8080":      "[::1]:8080",
		"127.0.0.1:9541": "127.0.0.1:9541",
		"10.0.0.5:8080":  "10.0.0.5:8080",
		"localhost:8080": "localhost:8080",
	}
	for in, want := range tests {
		if got := localAddr(in); got != want {
			t.Errorf("localAddr(%q) = %q, want %q", in, got, want)
		}
	}
}
