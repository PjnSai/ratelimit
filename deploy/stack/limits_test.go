//go:build stack

package stack

import (
	"encoding/json"
	"errors"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// createBurst is the create rule's burst in config/rules.yaml. It refills at
// one a minute, so a test never sees one come back.
const createBurst = 10

func wantStatuses(t *testing.T, got []string, allowed, denied int) {
	t.Helper()
	want := slices.Concat(slices.Repeat([]string{"200"}, allowed), slices.Repeat([]string{"429"}, denied))
	if !slices.Equal(got, want) {
		t.Errorf("statuses = %v, want %v", got, want)
	}
}

// SPEC 6.3, protection 3.
func TestOnlyExpectedPortsAreOpen(t *testing.T) {
	want := map[string]int{"nginx": 8080, "ratelimit-1": 9090, "ratelimit-2": 9090}
	found := map[string]bool{}
	for line := range strings.Lines(mustCompose(t, "ps", "--format", "json")) {
		var c struct {
			Service    string
			Publishers []struct {
				URL           string
				TargetPort    int
				PublishedPort int
			}
		}
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		for _, p := range c.Publishers {
			if p.PublishedPort == 0 {
				continue
			}
			if p.URL != "127.0.0.1" || p.TargetPort != want[c.Service] {
				t.Errorf("%s publishes %s:%d for port %d", c.Service, p.URL, p.PublishedPort, p.TargetPort)
			}
			found[c.Service] = true
		}
	}
	if len(found) != len(want) {
		t.Errorf("published services = %v, want %v", found, want)
	}
}

// ADR-43 item 1: only containers can show this, because requests from the PC
// all share one address.
func TestEachClientHasItsOwnLimit(t *testing.T) {
	fresh(t)
	mark := len(nginxLog(t))
	wantStatuses(t, createLinks(t, "client-1", "nginx", createBurst+2), createBurst, 2)

	upstreams := map[string]bool{}
	for _, e := range newEntries(t, mark, createBurst+2) {
		upstreams[e.Upstream] = true
	}
	if len(upstreams) != 2 {
		t.Errorf("handled by %v, want both limiters sharing one count", upstreams)
	}
	wantStatuses(t, createLinks(t, "client-2", "nginx", createBurst+1), createBurst, 1)
}

// SPEC 6.3, protection 1.
func TestFakeForwardedForIsReplaced(t *testing.T) {
	fresh(t)
	wantStatuses(t, createLinks(t, "client-1", "nginx", createBurst), createBurst, 0)
	wantStatuses(t, createLinks(t, "client-1", "nginx", 1, "-H", "X-Forwarded-For: 198.51.100.7"), 0, 1)

	out := mustCurl(t, "client-1", "-H", "X-Forwarded-For: 198.51.100.7", "http://nginx:8080/")
	wantForwardedFor(t, out, address(t, "client-1"))
}

// SPEC 6.3, protection 2: NGINX keeps what the client sent and adds the real
// address after it.
func TestFakeForwardedForIsIgnoredWhenNginxAppends(t *testing.T) {
	fresh(t)
	fake := []string{"-H", "X-Forwarded-For: 198.51.100.7"}
	wantStatuses(t, createLinks(t, "client-1", "nginx-append", createBurst, fake...), createBurst, 0)
	wantStatuses(t, createLinks(t, "client-1", "nginx-append", 1, "-H", "X-Forwarded-For: 198.51.100.8"), 0, 1)
	// Same fake address, different real one.
	wantStatuses(t, createLinks(t, "client-2", "nginx-append", 1, fake...), 1, 0)

	out := mustCurl(t, "client-1", append(fake, "http://nginx-append:8080/")...)
	wantForwardedFor(t, out, address(t, "client-1"))
}

// wantForwardedFor checks the X-Forwarded-For lines whoami echoes back.
func wantForwardedFor(t *testing.T, body, ip string) {
	t.Helper()
	got := regexp.MustCompile(`(?mi)^X-Forwarded-For: (.*?)\r?$`).FindAllStringSubmatch(body, -1)
	if len(got) != 1 || got[0][1] != ip {
		t.Errorf("upstream got X-Forwarded-For %q, want only %s", got, ip)
	}
}

func TestRequestsThatSkipNginxAreRefused(t *testing.T) {
	for _, host := range []string{"ratelimit-1", "ratelimit-2"} {
		out := mustCurl(t, "client-1", "-w", "%{http_code}", "http://"+host+":8080/")
		if want := "{\"error\":\"bad_request\"}\n400"; out != want {
			t.Errorf("%s: got %q, want %q", host, out, want)
		}
	}
}

// ADR-39. client-1 is on the same network as NGINX, so what it can't reach,
// NGINX can't either.
func TestRedisAndUpstreamAreOutOfReach(t *testing.T) {
	for _, target := range []string{address(t, "redis") + ":6379", address(t, "whoami") + ":80"} {
		out, err := curl("client-1", "--connect-timeout", "3", "http://"+target)
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("%s: got %q, error %v; want a failed connection", target, out, err)
		}
		// curl: 7 couldn't connect, 28 timed out.
		if code := exit.ExitCode(); code != 7 && code != 28 {
			t.Errorf("%s: curl exit code %d, want 7 or 28\n%v", target, code, err)
		}
	}
}

func TestInspectOnTheRunningStack(t *testing.T) {
	fresh(t)
	createLinks(t, "client-1", "nginx", 3)
	ip := address(t, "client-1")
	// Twice, because looking mustn't spend anything.
	for range 2 {
		out := mustCompose(t, "exec", "-T", "ratelimit-2", "/app/ratelimit", "inspect", "--rule", "create", "--ip", ip)
		if !strings.Contains(out, "tokens left: 7.") {
			t.Errorf("after 3 of 10 requests, inspect says:\n%s", out)
		}
		if strings.Contains(out, ip) {
			t.Error("inspect printed the IP")
		}
	}
}

// ADR-24, SPEC 6.11 and 6.12.
func TestNothingPrivateIsShown(t *testing.T) {
	fresh(t)
	const token = "stack-test-manage-token"
	mark := len(nginxLog(t))
	mustCurl(t, "client-1", "-o", "/dev/null", "http://nginx:8080/api/v1/manage/"+token+"?n=[1-12]")
	newEntries(t, mark, 12)
	// A limiter writes its line for a refused request before answering, but
	// Docker can be a moment behind.
	time.Sleep(time.Second)

	secrets := map[string]string{
		"identity secret": identitySecret,
		"Redis password":  redisPassword,
	}
	check := func(where, text string, private map[string]string) {
		t.Helper()
		for name, value := range private {
			if regexp.MustCompile(`(^|[^0-9.])` + regexp.QuoteMeta(value) + `($|[^0-9.])`).MatchString(text) {
				t.Errorf("%s shows the %s", where, name)
			}
		}
	}
	for _, service := range []string{"nginx", "ratelimit-1", "ratelimit-2", "redis"} {
		out, err := docker(time.Minute, "inspect", containerID(t, service))
		if err != nil {
			t.Fatal(err)
		}
		check("docker inspect "+service, out, secrets)

		logs := mustCompose(t, "logs", "--no-color", "--no-log-prefix", service)
		check(service+"'s log", logs, secrets)
		check(service+"'s log", logs, map[string]string{
			"client IP":    address(t, "client-1"),
			"manage token": token,
		})
	}
}
