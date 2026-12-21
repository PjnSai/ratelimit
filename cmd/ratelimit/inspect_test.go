package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/PjnSai/ratelimit/internal/config"
	"github.com/PjnSai/ratelimit/internal/proxy"
)

const inspectIP = "203.0.113.7"

func runInspect(args ...string) (string, error) {
	var out bytes.Buffer
	err := run(context.Background(), append([]string{"inspect"}, args...), &out)
	return out.String(), err
}

func TestInspectRefusesBadArguments(t *testing.T) {
	const badIP, badRule = "--ip must be", "--rule must be one of"
	cases := map[string]struct {
		args []string
		want string
	}{
		"no flags":     {nil, badRule},
		"no ip":        {[]string{"--rule", "create"}, badIP},
		"no rule":      {[]string{"--ip", inspectIP}, badRule},
		"unknown rule": {[]string{"--rule", "everything", "--ip", inspectIP}, badRule},
		"bad ip":       {[]string{"--rule", "create", "--ip", "203.0.113.999"}, badIP},
		"ip with port": {[]string{"--rule", "create", "--ip", inspectIP + ":80"}, badIP},
		"zone":         {[]string{"--rule", "create", "--ip", "fe80::1%eth0"}, badIP},
		"extra":        {[]string{"--rule", "create", "--ip", inspectIP, "more"}, "no other arguments"},
		"unknown flag": {[]string{"--rule", "create", "--ip", inspectIP, "--write"}, "flag provided but not defined"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			out, err := runInspect(c.args...)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v, want %q (printed %q)", err, c.want, out)
			}
			for _, a := range c.args {
				if strings.Contains(a, "203.0.113") || strings.Contains(a, "fe80") {
					if strings.Contains(err.Error(), a) || strings.Contains(out, a) {
						t.Errorf("the address was printed back: %v", err)
					}
				}
			}
		})
	}
}

func TestInspectListsKnownRules(t *testing.T) {
	_, err := runInspect("--rule", "nope", "--ip", inspectIP)
	for _, r := range config.KnownRules() {
		if err == nil || !strings.Contains(err.Error(), r) {
			t.Fatalf("error %v should list %s", err, r)
		}
	}
}

func TestInspectWithRedisDownHidesTheIP(t *testing.T) {
	setServeEnv(t, config.EnvLocal, shippedRules, "http://127.0.0.1:1")
	out, err := runInspect("--rule", "create", "--ip", inspectIP)
	if err == nil {
		t.Fatal("no error with Redis down")
	}
	if strings.Contains(err.Error()+out, inspectIP) {
		t.Errorf("the address was printed: %v %q", err, out)
	}
}

func TestInspectNeedsTheSecret(t *testing.T) {
	setServeEnv(t, config.EnvLocal, shippedRules, "http://127.0.0.1:1")
	t.Setenv("IDENTITY_SECRET", "")
	if _, err := runInspect("--rule", "create", "--ip", inspectIP); err == nil || !strings.Contains(err.Error(), "IDENTITY_SECRET") {
		t.Errorf("error = %v, want an IDENTITY_SECRET error", err)
	}
}

func TestPrintState(t *testing.T) {
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	bucket := config.Rule{Algorithm: config.AlgTokenBucket, Burst: 5, Rate: 10, Per: time.Hour}
	window := config.Rule{Algorithm: config.AlgFixedWindow, Limit: 120, Per: time.Minute}
	slidingLog := config.Rule{Algorithm: config.AlgSlidingLog, Limit: 5, Per: 15 * time.Minute}

	cases := []struct {
		name  string
		asked string
		rule  config.Rule
		st    proxy.State
		want  []string
	}{
		{"new bucket", "create", bucket,
			proxy.State{Rule: "create", Algorithm: config.AlgTokenBucket, Tokens: 5, Remaining: 5, Now: now},
			[]string{"create (token_bucket, burst 5, 10 every 1h0m0s)", "tokens left: 5.00 of 5", "no, 5 more allowed now", "nothing counted, full allowance", "redis time:  2026-12-19 14:00:00 UTC"}},
		{"blocked bucket", "create", bucket,
			proxy.State{Rule: "create", Algorithm: config.AlgTokenBucket, Counted: true, Tokens: 0.25, Blocked: true,
				RetryAfter: 4*time.Minute + 30*time.Second + time.Millisecond, Reset: now.Add(29 * time.Minute), Now: now},
			[]string{"tokens left: 0.25 of 5", "yes, next request allowed in 4m31s", "full again:  2026-12-19 14:29:00 UTC (in 29m0s)"}},
		{"fixed window", "redirect", window,
			proxy.State{Rule: "redirect", Algorithm: config.AlgFixedWindow, Counted: true, Used: 7, Remaining: 113, Reset: now.Add(40 * time.Second), Now: now},
			[]string{"redirect (fixed_window, 120 per 1m0s)", "used:        7 of 120 this window", "window ends: 2026-12-19 14:00:40 UTC (in 40s)"}},
		{"sliding log", "admin_login", slidingLog,
			proxy.State{Rule: "admin_login", Algorithm: config.AlgSlidingLog, Counted: true, Used: 5, Blocked: true, RetryAfter: time.Minute, Reset: now.Add(time.Minute), Now: now},
			[]string{"used:        5 of 5 in the last 15m0s", "yes, next request allowed in 1m0s", "next slot:   2026-12-19 14:01:00 UTC"}},
		{"fallback", "admin", window,
			proxy.State{Rule: "default", Algorithm: config.AlgFixedWindow, Remaining: 120, Now: now},
			[]string{"admin isn't in the rules file, so its requests count under default."}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			printState(&out, c.asked, c.rule, c.st)
			for _, w := range c.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, out.String())
				}
			}
		})
	}
}
