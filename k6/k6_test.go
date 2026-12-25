package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PjnSai/ratelimit/internal/config"
)

var start = time.Date(2026, 1, 1, 12, 0, 58, 0, time.UTC)

// allowedAt builds allowed requests at these offsets from start.
func allowedAt(offsets ...time.Duration) []request {
	var out []request
	for _, d := range offsets {
		out = append(out, request{start.Add(d), true})
	}
	return out
}

func TestMostAllowed(t *testing.T) {
	const s = time.Second
	denied := request{start.Add(s), false}
	for name, tc := range map[string]struct {
		reqs   []request
		window time.Duration
		want   int
	}{
		"none":                        {nil, s, 0},
		"only denied":                 {[]request{denied}, s, 0},
		"denied not counted":          {append(allowedAt(0), denied), 5 * s, 1},
		"all close together":          {allowedAt(0, 1, 2), s, 3},
		"exactly one window apart":    {allowedAt(0, 5*s), 5 * s, 1},
		"just under one window apart": {allowedAt(0, 5*s-1), 5 * s, 2},
		"busiest part is in the end":  {allowedAt(0, 10*s, 20*s, 21*s, 22*s), 5 * s, 3},
		"busiest part is the start":   {allowedAt(0, 1*s, 2*s, 20*s), 5 * s, 3},
	} {
		if got := mostAllowed(tc.reqs, tc.window); got != tc.want {
			t.Errorf("%s: got %d, want %d", name, got, tc.want)
		}
	}
}

func point(metric, algorithm, status string, value int) string {
	return fmt.Sprintf(`{"metric":%q,"type":"Point","data":{"time":"2026-01-01T12:00:00.5Z","value":%d,"tags":{"algorithm":%q,"status":%q}}}`+"\n",
		metric, value, algorithm, status)
}

func TestReadRequests(t *testing.T) {
	good := `{"type":"Metric","data":{"name":"http_reqs"},"metric":"http_reqs"}` + "\n"
	for _, a := range algorithms {
		good += point("http_reqs", a, "200", 1) + point("http_reqs", a, "429", 1) + point("checks", a, "", 1)
	}
	got, err := readRequests(strings.NewReader(good))
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range algorithms {
		if len(got[a]) != 2 || allowed(got[a]) != 1 {
			t.Errorf("%s: got %v, want one allowed and one denied", a, got[a])
		}
	}

	swap := func(from, to string) string { return strings.Replace(good, from, to, 1) }
	for name, tc := range map[string]struct{ output, want string }{
		"nothing sent":       {"", "got 0 requests"},
		"Redis error":        {swap(`"429"`, `"503"`), "status 503"},
		"can't connect":      {swap(`"200"`, `"0"`), "status 0"},
		"failed check":       {good + point("checks", "sliding_log", "", 0), "check failed"},
		"dropped iterations": {good + point("dropped_iterations", "", "", 1), "too busy"},
		"uneven traffic":     {good + point("http_reqs", "sliding_log", "200", 1), "same number"},
		"route never called": {strings.ReplaceAll(good, "token_bucket", "other"), "token_bucket got 0"},
		"not JSON":           {good + "panic\n", "k6 output"},
	} {
		_, err := readRequests(strings.NewReader(tc.output))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got error %v, want one with %q", name, err, tc.want)
		}
	}
}

func TestCrossesEdge(t *testing.T) {
	// Ten a second. The edge is two seconds after start.
	traffic := func(from, to time.Duration) []request {
		var out []request
		for d := from; d < to; d += 100 * time.Millisecond {
			out = append(out, request{start.Add(d), false})
		}
		return out
	}
	if !crossesEdge(traffic(0, time.Minute), time.Minute) {
		t.Error("traffic on both sides was refused")
	}
	if crossesEdge(traffic(1500*time.Millisecond, time.Minute), time.Minute) {
		t.Error("half a second before the edge was accepted")
	}
	if crossesEdge(traffic(0, 2500*time.Millisecond), time.Minute) {
		t.Error("half a second after the edge was accepted")
	}
	if crossesEdge(traffic(3*time.Second, time.Minute), time.Minute) {
		t.Error("traffic that starts after the edge was accepted")
	}
}

func TestCheckPeaks(t *testing.T) {
	good := func() map[string]peak {
		return map[string]peak{"fixed_window": {20, 20}, "sliding_log": {10, 10}, "token_bucket": {10, 19}}
	}
	if err := checkPeaks(good()); err != nil {
		t.Errorf("expected results refused: %v", err)
	}
	for algorithm, bad := range map[string][]peak{
		"fixed_window": {{10, 20}, {20, 21}, {21, 21}},
		"sliding_log":  {{11, 11}, {10, 11}, {9, 9}},
		"token_bucket": {{12, 19}, {10, 21}, {10, 10}},
	} {
		for _, p := range bad {
			peaks := good()
			peaks[algorithm] = p
			if err := checkPeaks(peaks); err == nil {
				t.Errorf("%s with %+v: accepted", algorithm, p)
			}
		}
	}
}

// The limiter would refuse a bad file too, but only once Docker has started it.
func TestRulesAreValid(t *testing.T) {
	data, err := os.ReadFile("rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("RATELIMIT_ENV", "local")
	t.Setenv("IDENTITY_SECRET", strings.Repeat("0f", 32))
	t.Setenv("IDENTITY_SECRET_FILE", "")
	for _, tc := range []struct {
		limit  int
		period time.Duration
	}{{10, time.Minute}, {100, 24 * time.Hour}, {1000, 24 * time.Hour}} {
		path := filepath.Join(t.TempDir(), "rules.yaml")
		if err := os.WriteFile(path, []byte(fillRules(string(data), tc.limit, tc.period)), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("RULES_FILE", path)
		cfg, err := config.Load()
		if err != nil {
			t.Errorf("limit %d: %v", tc.limit, err)
			continue
		}
		for name, r := range cfg.Settings.Rules {
			if max(r.Limit, r.Burst) != tc.limit || r.Per != tc.period || r.Fail != "closed" {
				t.Errorf("limit %d per %s: %s is %+v", tc.limit, tc.period, name, r)
			}
		}
	}
}
