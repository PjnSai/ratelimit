//go:build stack

package stack

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// NGINX waits 6s for a stuck limiter (ADR-44). The ranges leave room for a
// slow machine, but the one for a single wait ends before two waits (12s).
const (
	oneWaitMin  = 5 * time.Second
	oneWaitMax  = 10 * time.Second
	twoWaitsMin = 11 * time.Second
	twoWaitsMax = 18 * time.Second
)

// pause freezes containers: connections are still accepted, but nothing
// answers.
func pause(t *testing.T, services ...string) {
	t.Helper()
	// Fails if the test has already woken them. If it hasn't worked, the next
	// test's fresh fails.
	t.Cleanup(func() { _, _ = compose(time.Minute, append([]string{"unpause"}, services...)...) })
	mustCompose(t, append([]string{"pause"}, services...)...)
}

// SPEC 6.6: a rolling restart loses nothing.
func TestStoppingOneLimiterLosesNoRequests(t *testing.T) {
	fresh(t)
	t.Cleanup(func() { mustCompose(t, "start", "ratelimit-1") })
	mark := len(nginxLog(t))

	// Four at once, so both limiters have some in progress. whoami waits
	// before it answers. POSTs, because NGINX would hide a dropped GET by
	// sending it to the other limiter.
	var inFlight sync.WaitGroup
	slow := make([]reply, 4)
	for i := range slow {
		inFlight.Go(func() { slow[i] = request(http.MethodPost, "/?wait=3s") })
	}
	time.Sleep(500 * time.Millisecond)

	stopped := make(chan error, 1)
	go func() {
		_, err := compose(time.Minute, "stop", "ratelimit-1")
		stopped <- err
	}()
	sent := 0
	for done := false; !done; sent++ {
		select {
		case err := <-stopped:
			if err != nil {
				t.Fatal(err)
			}
			done = true
		case <-time.After(100 * time.Millisecond):
		}
		if r := get("/abcdefg"); r.status != http.StatusOK {
			t.Errorf("request %d while stopping: %v", sent, r)
		}
	}
	inFlight.Wait()
	for i, r := range slow {
		if r.status != http.StatusOK {
			t.Errorf("request %d in progress when the limiter stopped: %v", i, r)
		}
	}
	busy := map[string]bool{}
	for _, e := range newEntries(t, mark, sent+len(slow)) {
		if s, err := strconv.ParseFloat(e.Seconds, 64); err == nil && s >= 3 {
			busy[e.Upstream] = true
		}
	}
	if len(busy) != 2 {
		t.Errorf("slow requests were on %v, want some on each limiter", busy)
	}

	// Once NGINX has noticed, at most one request finds the stopped limiter.
	mark = len(nginxLog(t))
	for range 10 {
		if r := get("/abcdefg"); r.status != http.StatusOK {
			t.Errorf("with one limiter stopped: %v", r)
		}
	}
	retried := 0
	used := map[string]bool{}
	for _, e := range newEntries(t, mark, 10) {
		tries := strings.Split(e.Upstream, ", ")
		if len(tries) > 1 {
			retried++
		}
		used[tries[len(tries)-1]] = true
	}
	if retried > 1 || len(used) != 1 {
		t.Errorf("%d of 10 requests tried the stopped limiter, answers from %v; want at most 1 and one limiter", retried, used)
	}

	mustCompose(t, "start", "ratelimit-1")
	waitForBoth(t)
}

// ADR-43 item 3.
func TestStuckLimiterDelaysOneGet(t *testing.T) {
	fresh(t)
	mark := len(nginxLog(t))
	pause(t, "ratelimit-1")

	delayed := 0
	for range 4 {
		r := get("/abcdefg")
		if r.status != http.StatusOK {
			t.Errorf("got %v, want 200 from the other limiter", r)
		}
		if r.took < time.Second {
			continue
		}
		delayed++
		if r.took < oneWaitMin || r.took > oneWaitMax {
			t.Errorf("delayed by %s, want %s to %s", r.took, oneWaitMin, oneWaitMax)
		}
	}
	if delayed != 1 {
		t.Errorf("%d of 4 requests were delayed, want 1", delayed)
	}
	var attempts []string
	for _, e := range newEntries(t, mark, 4) {
		if e.Attempts != "200" {
			attempts = append(attempts, e.Attempts)
		}
	}
	if len(attempts) != 1 || attempts[0] != "504, 200" {
		t.Errorf("retried attempts = %q, want one \"504, 200\"", attempts)
	}

	mustCompose(t, "unpause", "ratelimit-1")
	waitForBoth(t)
}

// A POST may already have been acted on, so it must never be sent twice.
func TestStuckLimiterPostIsNotResent(t *testing.T) {
	fresh(t)
	mark := len(nginxLog(t))
	pause(t, "ratelimit-1")

	// Requests alternate, so one of the first two gets the stuck limiter.
	var stuck []reply
	for range 2 {
		if r := request(http.MethodPost, "/api/v1/links"); r.status != http.StatusOK {
			stuck = append(stuck, r)
		}
	}
	if len(stuck) != 1 {
		t.Fatalf("%d of 2 requests failed, want 1: %v", len(stuck), stuck)
	}
	r := stuck[0]
	if r.status != http.StatusGatewayTimeout || r.body != "{\"error\":\"gateway_timeout\"}\n" {
		t.Errorf("got %v, want the JSON 504", r)
	}
	if r.took < oneWaitMin || r.took > oneWaitMax {
		t.Errorf("answered after %s, want %s to %s", r.took, oneWaitMin, oneWaitMax)
	}
	for _, e := range newEntries(t, mark, 2) {
		if strings.Contains(e.Attempts, ",") {
			t.Errorf("POST was tried twice: %s", e.Attempts)
		}
	}
}

func TestBothLimitersStuck(t *testing.T) {
	fresh(t)
	pause(t, "ratelimit-1", "ratelimit-2")
	r := get("/abcdefg")
	if r.status != http.StatusGatewayTimeout || r.body != "{\"error\":\"gateway_timeout\"}\n" {
		t.Errorf("got %v, want the JSON 504", r)
	}
	if r.took < twoWaitsMin || r.took > twoWaitsMax {
		t.Errorf("answered after %s, want %s to %s", r.took, twoWaitsMin, twoWaitsMax)
	}
}
