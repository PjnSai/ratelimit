package proxy

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rec := serve(m.Handler(), newRequest(http.MethodGet, "/metrics", "", nil))
	wantStatus(t, rec, http.StatusOK)
	return rec.Body.String()
}

func wantMetric(t *testing.T, text, series string, want float64) {
	t.Helper()
	for line := range strings.Lines(text) {
		name, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok && name == series {
			got, err := strconv.ParseFloat(value, 64)
			if err != nil || got != want {
				t.Errorf("%s = %s, want %v", series, value, want)
			}
			return
		}
	}
	t.Errorf("no %s in metrics", series)
}

func TestMetricsCountDecisions(t *testing.T) {
	needRedis(t)
	p := newTestProxy(t, testSettings(), rdb, newSecret(t))
	for range 2 {
		wantStatus(t, p.do(http.MethodGet, "/abc1234", "203.0.113.7"), http.StatusOK)
	}
	wantStatus(t, p.do(http.MethodGet, "/abc1234", "203.0.113.7"), http.StatusTooManyRequests)

	text := scrape(t, p.metrics)
	wantMetric(t, text, `ratelimit_requests_total{decision="allowed",rule="redirect"}`, 2)
	wantMetric(t, text, `ratelimit_requests_total{decision="denied",rule="redirect"}`, 1)
	wantMetric(t, text, `ratelimit_check_duration_seconds_count{rule="redirect"}`, 3)
	wantMetric(t, text, `ratelimit_redis_errors_total{rule="redirect"}`, 0)
	// Rules nobody has used yet still show, at zero.
	wantMetric(t, text, `ratelimit_requests_total{decision="denied",rule="create"}`, 0)
	wantMetric(t, text, `ratelimit_upstream_errors_total`, 0)
}

func TestMetricsCountRedisFailures(t *testing.T) {
	s := testSettings()
	s.RedisTimeout = 500 * time.Millisecond
	p := newTestProxy(t, s, offlineRedis(t), newSecret(t))
	wantStatus(t, p.do(http.MethodGet, "/abc1234", "203.0.113.7"), http.StatusOK)
	wantStatus(t, p.do(http.MethodPost, "/api/v1/admin/login", "203.0.113.7"), http.StatusServiceUnavailable)

	text := scrape(t, p.metrics)
	wantMetric(t, text, `ratelimit_requests_total{decision="fail_open",rule="redirect"}`, 1)
	wantMetric(t, text, `ratelimit_fail_open_total{rule="redirect"}`, 1)
	wantMetric(t, text, `ratelimit_redis_errors_total{rule="redirect"}`, 1)
	wantMetric(t, text, `ratelimit_requests_total{decision="fail_closed",rule="admin_login"}`, 1)
	wantMetric(t, text, `ratelimit_redis_errors_total{rule="admin_login"}`, 1)
	wantMetric(t, text, `ratelimit_fail_open_total{rule="admin_login"}`, 0)
}

func TestMetricsCountUpstreamErrors(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	s := testSettings()
	s.RedisTimeout = 500 * time.Millisecond
	h, _, _, m := build(t, s, offlineRedis(t), newSecret(t), &url.URL{Scheme: "http", Host: addr})
	wantStatus(t, serve(h, newRequest(http.MethodGet, "/abc1234", "203.0.113.7", nil)), http.StatusBadGateway)
	wantMetric(t, scrape(t, m), `ratelimit_upstream_errors_total`, 1)
}

// Labels may only be rule, decision and the histogram's le, so no client
// detail can end up in a metric (SPEC 6.9).
func TestMetricsHoldNoIdentity(t *testing.T) {
	needRedis(t)
	const ip = "203.0.113.7"
	p := newTestProxy(t, testSettings(), rdb, newSecret(t))
	for range 3 {
		p.do(http.MethodGet, "/abc1234", ip)
	}
	text := scrape(t, p.metrics)
	id, _ := p.hasher.Key(netip.MustParseAddr(ip))
	if strings.Contains(text, ip) || strings.Contains(text, id) {
		t.Error("metrics contain the client IP or its hash")
	}
	label := regexp.MustCompile(`([a-z_]+)="`)
	allowed := map[string]bool{"rule": true, "decision": true, "le": true}
	for line := range strings.Lines(text) {
		if !strings.HasPrefix(line, "ratelimit_") {
			continue
		}
		for _, m := range label.FindAllStringSubmatch(line, -1) {
			if !allowed[m[1]] {
				t.Errorf("label %q in %s", m[1], line)
			}
		}
	}
}

func TestReadRedisInfo(t *testing.T) {
	needRedis(t)
	m := NewMetrics()
	if err := m.readRedisInfo(context.Background(), rdb, time.Second); err != nil {
		t.Fatalf("readRedisInfo: %v", err)
	}
	if m.usedMemory.Load() == 0 {
		t.Error("used memory read as 0")
	}
	text := scrape(t, m)
	for _, name := range []string{"ratelimit_redis_used_memory_bytes", "ratelimit_redis_maxmemory_bytes", "ratelimit_redis_evicted_keys_total"} {
		if !strings.Contains(text, "\n"+name+" ") {
			t.Errorf("no %s in metrics", name)
		}
	}
}

func TestReadRedisInfoFailsWithRedisDown(t *testing.T) {
	m := NewMetrics()
	if err := m.readRedisInfo(context.Background(), offlineRedis(t), 500*time.Millisecond); err == nil {
		t.Error("no error with Redis down")
	}
}

func TestParseInfo(t *testing.T) {
	info := "# Memory\r\nused_memory:1048576\r\nmaxmemory:67108864\r\n\r\n# Stats\r\nevicted_keys:3\r\n"
	got := parseInfo(info)
	want := map[string]string{"used_memory": "1048576", "maxmemory": "67108864", "evicted_keys": "3"}
	if len(got) != len(want) {
		t.Errorf("parseInfo = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestMemoryHigh(t *testing.T) {
	tests := []struct {
		used, limit uint64
		want        bool
	}{
		{79, 100, false},
		{80, 100, true},
		{100, 100, true},
		{1 << 40, 0, false}, // maxmemory 0 means no limit
	}
	for _, tt := range tests {
		if got := memoryHigh(tt.used, tt.limit); got != tt.want {
			t.Errorf("memoryHigh(%d, %d) = %v, want %v", tt.used, tt.limit, got, tt.want)
		}
	}
}

func TestPollRedisWarnsAndStops(t *testing.T) {
	var logs bytes.Buffer
	m := NewMetrics()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		m.PollRedis(ctx, offlineRedis(t), time.Hour, 200*time.Millisecond, slog.New(slog.NewJSONHandler(&logs, nil)))
		close(done)
	}()
	time.Sleep(500 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("PollRedis didn't stop when its context ended")
	}
	if !strings.Contains(logs.String(), "reading Redis INFO failed") {
		t.Errorf("logs = %s, want a warning about INFO", logs.String())
	}
}
