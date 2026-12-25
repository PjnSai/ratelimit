package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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

func line(metric, algorithm, status string, value int) string {
	return fmt.Sprintf(`{"metric":%q,"type":"Point","data":{"time":"2026-01-01T12:00:00.5Z","value":%d,"tags":{"algorithm":%q,"status":%q}}}`+"\n",
		metric, value, algorithm, status)
}

func TestReadRequests(t *testing.T) {
	good := `{"type":"Metric","data":{"name":"http_reqs"},"metric":"http_reqs"}` + "\n"
	for _, a := range algorithms {
		good += line("http_reqs", a, "200", 1) + line("http_reqs", a, "429", 1) + line("checks", a, "", 1)
	}
	read := func(output string) (requests, error) {
		points, err := readPoints(strings.NewReader(output))
		if err != nil {
			return nil, err
		}
		return byAlgorithm(points)
	}
	got, err := read(good)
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
		"failed check":       {good + line("checks", "sliding_log", "", 0), "check failed"},
		"dropped iterations": {good + line("dropped_iterations", "", "", 1), "too busy"},
		"uneven traffic":     {good + line("http_reqs", "sliding_log", "200", 1), "same number"},
		"route never called": {strings.ReplaceAll(good, "token_bucket", "other"), "token_bucket got 0"},
		"not JSON":           {good + "panic\n", "k6 output"},
	} {
		_, err := read(tc.output)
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

// loadRules checks a rules file the way the limiter does at startup.
func loadRules(t *testing.T, rules string) config.Settings {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rules.yaml")
	if err := os.WriteFile(path, []byte(rules), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RATELIMIT_ENV", "local")
	t.Setenv("IDENTITY_SECRET", strings.Repeat("0f", 32))
	t.Setenv("IDENTITY_SECRET_FILE", "")
	t.Setenv("RULES_FILE", path)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Settings
}

func TestLimitRulesAreValid(t *testing.T) {
	t.Chdir("..")
	for _, tc := range []struct {
		limit  int
		period time.Duration
	}{{10, time.Minute}, {100, 24 * time.Hour}, {1000, 24 * time.Hour}} {
		rules, err := limitRules(tc.limit, tc.period)
		if err != nil {
			t.Fatal(err)
		}
		for name, r := range loadRules(t, rules).Rules {
			if max(r.Limit, r.Burst) != tc.limit || r.Per != tc.period || r.Fail != "closed" {
				t.Errorf("limit %d per %s: %s is %+v", tc.limit, tc.period, name, r)
			}
		}
	}
}

// Timings only mean something with the timeouts the real rules use.
func TestHighRulesMatchTheRealOnes(t *testing.T) {
	t.Chdir("..")
	var got [2]config.Settings
	for i, path := range []string{highRulesFile, "config/rules.yaml"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		got[i] = loadRules(t, string(data))
	}
	high, normal := got[0], got[1]
	for name, r := range high.Rules {
		if r.Algorithm != normal.Rules[name].Algorithm || r.Fail != normal.Rules[name].Fail {
			t.Errorf("%s is %s and fails %s, unlike the real one", name, r.Algorithm, r.Fail)
		}
		if r.Burst < 1_000_000 {
			t.Errorf("%s has a burst of %d, which a run could reach", name, r.Burst)
		}
	}
	high.Rules, normal.Rules = nil, nil
	if !reflect.DeepEqual(high, normal) {
		t.Errorf("settings are %+v, want %+v", high, normal)
	}
}

func durations(phase string, ms ...float64) []point {
	var out []point
	for _, v := range ms {
		p := point{Metric: "http_req_duration"}
		p.Data.Value = v
		p.Data.Tags.Phase = phase
		out = append(out, p)
	}
	return out
}

func TestReadTiming(t *testing.T) {
	var ms []float64
	for i := 100; i > 0; i-- {
		ms = append(ms, float64(i))
	}
	points := append(durations("warmup", 5000, 6000), durations("measure", ms...)...)
	got, err := readTiming(points, 100)
	if want := (timing{50, 95, 99}); err != nil || got != want {
		t.Errorf("got %v, error %v, want %v", got, err, want)
	}
	if _, err := readTiming(points, 102); err == nil {
		t.Error("two missing requests were accepted")
	}
	if _, err := readTiming(points, 98); err == nil {
		t.Error("two extra requests were accepted")
	}
}

func TestDelayTable(t *testing.T) {
	direct := []timing{{1, 2, 3}, {1, 2, 3}, {1, 2, 3}}
	for p95, want := range map[float64]string{
		3:    "Added at p95: 1.00 (middle run, all from 0.50 to 20.00). The target of under 5 was met.",
		7:    "Added at p95: 5.00 (middle run, all from 0.50 to 20.00). The target of under 5 was missed.",
		6.99: "Added at p95: 4.99 (middle run, all from 0.50 to 20.00). The target of under 5 was met.",
	} {
		got := delayTable(direct, []timing{{2, 22, 30}, {2, p95, 9}, {2, 2.5, 4}})
		if !strings.Contains(got, want) {
			t.Errorf("middle run with a p95 of %g: got\n%s\nwant %q", p95, got, want)
		}
	}
}
