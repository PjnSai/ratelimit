package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/PjnSai/ratelimit/internal/config"
	"github.com/PjnSai/ratelimit/internal/identity"
	"github.com/PjnSai/ratelimit/internal/testredis"
)

// rdb is nil when the tests run with -short, and tests that need it skip.
var rdb *redis.Client

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	flag.Parse()
	if testing.Short() {
		return m.Run()
	}
	c, stop, err := testredis.Start(context.Background())
	if err != nil {
		log.Print(err)
		return 1
	}
	defer stop()
	rdb = c
	return m.Run()
}

func needRedis(t *testing.T) {
	t.Helper()
	if rdb == nil {
		t.Skip("needs Docker; run without -short")
	}
}

// offlineRedis never reaches a server, like a Redis that's down.
func offlineRedis(t *testing.T) *redis.Client {
	t.Helper()
	c := redis.NewClient(&redis.Options{
		Addr:                  "127.0.0.1:1",
		DialTimeout:           200 * time.Millisecond,
		MaxRetries:            -1,
		ContextTimeoutEnabled: true,
	})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// testSettings has small limits that only refill once an hour, so a test
// can run out without waiting. There's no admin rule, so admin paths fall
// back to default.
func testSettings() config.Settings {
	tb := func(burst int) config.Rule {
		return config.Rule{Algorithm: config.AlgTokenBucket, Burst: burst, Rate: 1, Per: time.Hour, Fail: config.FailOpen}
	}
	return config.Settings{
		RedisTimeout:   time.Second,
		TrustProxyHops: 1,
		MaxBodyBytes:   64,
		Upstream:       config.Upstream{DialTimeout: time.Second, ResponseHeaderTimeout: 2 * time.Second},
		Rules: map[string]config.Rule{
			config.RuleAdminLogin: {Algorithm: config.AlgSlidingLog, Limit: 2, Per: time.Hour, Fail: config.FailClosed},
			config.RuleCreate:     tb(3),
			config.RuleRedirect:   tb(2),
			config.RuleManage:     tb(5),
			config.RuleDefault:    tb(5),
		},
	}
}

// newSecret gives each test its own keys in the shared Redis.
func newSecret(t *testing.T) string {
	t.Helper()
	b := make([]byte, identity.MinSecretBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// seen is what the test upstream reports about the request it got.
type seen struct {
	Path      string   `json:"path"`
	XFF       []string `json:"xff"`
	Forwarded []string `json:"forwarded"`
	RealIP    []string `json:"real_ip"`
	XFHost    []string `json:"xf_host"`
	XFProto   []string `json:"xf_proto"`
	Body      string   `json:"body"`
}

type testProxy struct {
	h        *Handler
	upstream *httptest.Server
	hasher   *identity.Hasher
	metrics  *Metrics
	calls    atomic.Int32
	logs     *bytes.Buffer
}

// newTestProxy puts a handler in front of an upstream that echoes what it
// received and sends its own X-RateLimit headers, which the proxy must drop.
func newTestProxy(t *testing.T, s config.Settings, c redis.Scripter, secret string) *testProxy {
	t.Helper()
	p := &testProxy{}
	p.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-RateLimit-Limit", "999")
		w.Header().Set("X-Ratelimit-Extra", "1")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(seen{
			Path:      r.URL.Path,
			XFF:       r.Header.Values("X-Forwarded-For"),
			Forwarded: r.Header.Values("Forwarded"),
			RealIP:    r.Header.Values("X-Real-IP"),
			XFHost:    r.Header.Values("X-Forwarded-Host"),
			XFProto:   r.Header.Values("X-Forwarded-Proto"),
			Body:      string(body),
		})
	}))
	t.Cleanup(p.upstream.Close)
	u, err := url.Parse(p.upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	p.h, p.hasher, p.logs, p.metrics = build(t, s, c, secret, u)
	return p
}

func build(t *testing.T, s config.Settings, c redis.Scripter, secret string, upstream *url.URL) (*Handler, *identity.Hasher, *bytes.Buffer, *Metrics) {
	t.Helper()
	hasher, err := identity.NewHasher(secret)
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	m := NewMetrics()
	h, err := NewHandler(s, hasher, c, upstream, slog.New(slog.NewJSONHandler(logs, nil)), m)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h, hasher, logs, m
}

func newRequest(method, target, clientIP string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, target, body)
	if clientIP != "" {
		req.Header.Set("X-Forwarded-For", clientIP)
	}
	return req
}

func serve(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func (p *testProxy) do(method, target, clientIP string) *httptest.ResponseRecorder {
	return serve(p.h, newRequest(method, target, clientIP, nil))
}

func readSeen(t *testing.T, rec *httptest.ResponseRecorder) seen {
	t.Helper()
	var s seen
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
		t.Fatalf("upstream reply %q: %v", rec.Body.String(), err)
	}
	return s
}

func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d (body %q)", rec.Code, want, rec.Body.String())
	}
}

// wantOwnBody checks a reply the proxy wrote itself (SPEC 6.2).
func wantOwnBody(t *testing.T, rec *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	wantStatus(t, rec, status)
	if got := rec.Body.String(); got != body+"\n" {
		t.Errorf("body = %q, want %q", got, body+"\n")
	}
	hdr := rec.Header()
	if hdr.Get("Content-Type") != "application/json" || hdr.Get("X-Content-Type-Options") != "nosniff" || hdr.Get("Cache-Control") != "no-store" {
		t.Errorf("headers = %v, want JSON, nosniff and no-store", hdr)
	}
}

func TestAllowedRequestIsForwardedWithRateHeaders(t *testing.T) {
	needRedis(t)
	p := newTestProxy(t, testSettings(), rdb, newSecret(t))
	rec := p.do(http.MethodGet, "/abc1234", "203.0.113.7")
	wantStatus(t, rec, http.StatusOK)

	hdr := rec.Header()
	if got := hdr.Values("X-RateLimit-Limit"); len(got) != 1 || got[0] != "2" {
		t.Errorf("X-RateLimit-Limit = %v, want only the proxy's 2", got)
	}
	if got := hdr.Get("X-RateLimit-Remaining"); got != "1" {
		t.Errorf("X-RateLimit-Remaining = %q, want 1", got)
	}
	reset, err := strconv.ParseInt(hdr.Get("X-RateLimit-Reset"), 10, 64)
	if err != nil || reset < time.Now().Unix() {
		t.Errorf("X-RateLimit-Reset = %q, want Unix seconds not in the past", hdr.Get("X-RateLimit-Reset"))
	}
	if got := hdr.Get("X-Ratelimit-Extra"); got != "" {
		t.Errorf("shortlink's X-Ratelimit-Extra reached the client: %q", got)
	}
	if s := readSeen(t, rec); s.Path != "/abc1234" {
		t.Errorf("upstream saw path %q", s.Path)
	}
}

func TestOverTheLimitGets429(t *testing.T) {
	needRedis(t)
	p := newTestProxy(t, testSettings(), rdb, newSecret(t))
	for range 2 {
		wantStatus(t, p.do(http.MethodGet, "/abc1234", "203.0.113.7"), http.StatusOK)
	}
	rec := p.do(http.MethodGet, "/abc1234", "203.0.113.7")

	retry := rec.Header().Get("Retry-After")
	n, err := strconv.Atoi(retry)
	if err != nil || n < 1 {
		t.Fatalf("Retry-After = %q, want whole seconds, at least 1", retry)
	}
	wantOwnBody(t, rec, http.StatusTooManyRequests, `{"error":"rate_limited","retry_after":`+retry+`}`)
	if rec.Header().Get("X-RateLimit-Limit") != "2" || rec.Header().Get("X-RateLimit-Remaining") != "0" {
		t.Errorf("rate headers = %v, want limit 2 and remaining 0", rec.Header())
	}
	if got := p.calls.Load(); got != 2 {
		t.Errorf("upstream got %d requests, want 2", got)
	}
}

func TestRetryAfterRoundsUp(t *testing.T) {
	tests := map[time.Duration]int64{
		0:                                     1,
		time.Millisecond:                      1,
		time.Second:                           1,
		time.Second + 1:                       2,
		59*time.Second + 999*time.Millisecond: 60,
	}
	for d, want := range tests {
		if got := retryAfterSeconds(d); got != want {
			t.Errorf("retryAfterSeconds(%v) = %d, want %d", d, got, want)
		}
	}
}

func TestClientHeadersCannotChooseTheIP(t *testing.T) {
	needRedis(t)
	p := newTestProxy(t, testSettings(), rdb, newSecret(t))
	req := newRequest(http.MethodGet, "/api/v1/stats", "", nil)
	req.Header.Add("X-Forwarded-For", "6.6.6.6")
	req.Header.Add("X-Forwarded-For", "7.7.7.7, 203.0.113.7")
	req.Header.Set("Forwarded", "for=6.6.6.6")
	req.Header.Set("X-Real-IP", "6.6.6.6")
	req.Header.Set("X-Forwarded-Host", "evil.example")
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := serve(p.h, req)
	wantStatus(t, rec, http.StatusOK)

	s := readSeen(t, rec)
	if len(s.XFF) != 1 || s.XFF[0] != "203.0.113.7" {
		t.Errorf("upstream X-Forwarded-For = %v, want exactly [203.0.113.7]", s.XFF)
	}
	if len(s.Forwarded)+len(s.RealIP)+len(s.XFHost)+len(s.XFProto) != 0 {
		t.Errorf("client headers reached upstream: %+v", s)
	}
}

func TestHopsZeroUsesTheConnection(t *testing.T) {
	needRedis(t)
	s := testSettings()
	s.TrustProxyHops = 0
	p := newTestProxy(t, s, rdb, newSecret(t))
	req := newRequest(http.MethodGet, "/abc1234", "6.6.6.6", nil)
	req.RemoteAddr = "198.51.100.9:5555"
	rec := serve(p.h, req)
	wantStatus(t, rec, http.StatusOK)
	if got := readSeen(t, rec).XFF; len(got) != 1 || got[0] != "198.51.100.9" {
		t.Errorf("upstream X-Forwarded-For = %v, want [198.51.100.9]", got)
	}
}

// These are refused before Redis is asked, so they work with Redis down.
func TestRefusedRequestsAreNotForwarded(t *testing.T) {
	tests := []struct {
		name, method, target, ip string
		status                   int
		body                     string
	}{
		{"doubled slash", http.MethodPost, "/api/v1//admin/login", "203.0.113.7", http.StatusBadRequest, bodyBadRequest},
		{"dot segment", http.MethodGet, "/x/../metrics", "203.0.113.7", http.StatusBadRequest, bodyBadRequest},
		{"ops path", http.MethodGet, "/metrics", "203.0.113.7", http.StatusNotFound, bodyNotFound},
		{"ops path with POST", http.MethodPost, "/healthz", "203.0.113.7", http.StatusNotFound, bodyNotFound},
		{"no X-Forwarded-For", http.MethodGet, "/abc1234", "", http.StatusBadRequest, bodyBadRequest},
		{"X-Forwarded-For not an IP", http.MethodGet, "/abc1234", "localhost", http.StatusBadRequest, bodyBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newTestProxy(t, testSettings(), offlineRedis(t), newSecret(t))
			rec := p.do(tt.method, tt.target, tt.ip)
			wantOwnBody(t, rec, tt.status, tt.body)
			if rec.Header().Get("X-RateLimit-Limit") != "" {
				t.Error("refused request has rate headers")
			}
			if p.calls.Load() != 0 {
				t.Error("refused request reached upstream")
			}
		})
	}
}

func TestEachClientHasItsOwnBucket(t *testing.T) {
	needRedis(t)
	p := newTestProxy(t, testSettings(), rdb, newSecret(t))
	use := func(ip string, want int) {
		t.Helper()
		wantStatus(t, p.do(http.MethodGet, "/abc1234", ip), want)
	}
	use("203.0.113.7", http.StatusOK)
	use("203.0.113.7", http.StatusOK)
	use("203.0.113.7", http.StatusTooManyRequests)
	use("203.0.113.8", http.StatusOK)

	// Same /64 shares a bucket; the next /64 doesn't.
	use("2001:db8::1", http.StatusOK)
	use("2001:db8::2", http.StatusOK)
	use("2001:db8::3", http.StatusTooManyRequests)
	use("2001:db8:0:1::1", http.StatusOK)
}

func TestRulesHaveSeparateBucketsAndHashedKeys(t *testing.T) {
	needRedis(t)
	p := newTestProxy(t, testSettings(), rdb, newSecret(t))
	const ip = "203.0.113.7"
	for range 2 {
		wantStatus(t, p.do(http.MethodGet, "/abc1234", ip), http.StatusOK)
	}
	wantStatus(t, p.do(http.MethodGet, "/abc1234", ip), http.StatusTooManyRequests)
	wantStatus(t, p.do(http.MethodPost, "/api/v1/links", ip), http.StatusOK)

	id, err := p.hasher.Key(netip.MustParseAddr(ip))
	if err != nil {
		t.Fatal(err)
	}
	keys, err := rdb.Keys(context.Background(), "rl:*:"+id).Result()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"rl:redirect:" + id: true, "rl:create:" + id: true}
	if len(keys) != len(want) {
		t.Errorf("keys = %v, want %v", keys, want)
	}
	for _, k := range keys {
		if !want[k] {
			t.Errorf("unexpected key %q", k)
		}
	}

	all, err := rdb.Keys(context.Background(), "*"+ip+"*").Result()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 0 {
		t.Errorf("Redis keys hold the raw IP: %v", all)
	}
}

func TestUnlistedRuleFallsBackToDefault(t *testing.T) {
	needRedis(t)
	p := newTestProxy(t, testSettings(), rdb, newSecret(t))
	const ip = "203.0.113.7"
	rec := p.do(http.MethodGet, "/api/v1/admin/users", ip)
	wantStatus(t, rec, http.StatusOK)
	if got := rec.Header().Get("X-RateLimit-Limit"); got != "5" {
		t.Errorf("X-RateLimit-Limit = %q, want default's 5", got)
	}
	id, _ := p.hasher.Key(netip.MustParseAddr(ip))
	n, err := rdb.Exists(context.Background(), "rl:default:"+id, "rl:admin:"+id).Result()
	if err != nil || n != 1 {
		t.Errorf("Exists = %d, %v; want only the default key", n, err)
	}
}

func TestFailModesWhenRedisIsDown(t *testing.T) {
	s := testSettings()
	s.RedisTimeout = 500 * time.Millisecond
	p := newTestProxy(t, s, offlineRedis(t), newSecret(t))

	rec := p.do(http.MethodPost, "/api/v1/admin/login", "203.0.113.7")
	wantOwnBody(t, rec, http.StatusServiceUnavailable, bodyUnavailable)
	if got := rec.Header().Get("Retry-After"); got != "5" {
		t.Errorf("Retry-After = %q, want 5", got)
	}
	if p.calls.Load() != 0 {
		t.Error("fail-closed request reached upstream")
	}

	rec = p.do(http.MethodGet, "/abc1234", "203.0.113.7")
	wantStatus(t, rec, http.StatusOK)
	for k := range rec.Header() {
		if strings.HasPrefix(strings.ToLower(k), "x-ratelimit-") {
			t.Errorf("fail-open reply has %s", k)
		}
	}
	if p.calls.Load() != 1 {
		t.Error("fail-open request didn't reach upstream")
	}

	logs := p.logs.String()
	for _, want := range []string{`"decision":"fail_closed"`, `"decision":"fail_open"`} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs %s have no %s", logs, want)
		}
	}
}

// CLIENT PAUSE makes Redis hold every command, like a Redis that's stalled.
// The check must give up after redis_timeout, not go-redis's 3s default.
// Not parallel: the pause affects everything using this Redis.
func TestSlowRedisTimesOut(t *testing.T) {
	needRedis(t)
	opt := *rdb.Options()
	opt.ContextTimeoutEnabled = true
	opt.MaxRetries = -1
	c := redis.NewClient(&opt)
	t.Cleanup(func() { _ = c.Close() })
	s := testSettings()
	s.RedisTimeout = 100 * time.Millisecond
	p := newTestProxy(t, s, c, newSecret(t))

	const pause = 1500 * time.Millisecond
	if err := rdb.Do(context.Background(), "CLIENT", "PAUSE", pause.Milliseconds(), "ALL").Err(); err != nil {
		t.Fatal(err)
	}
	pausedUntil := time.Now().Add(pause)
	t.Cleanup(func() { time.Sleep(time.Until(pausedUntil) + 100*time.Millisecond) })

	start := time.Now()
	wantOwnBody(t, p.do(http.MethodPost, "/api/v1/admin/login", "203.0.113.7"), http.StatusServiceUnavailable, bodyUnavailable)
	wantStatus(t, p.do(http.MethodGet, "/abc1234", "203.0.113.7"), http.StatusOK)
	if took := time.Since(start); took > time.Second {
		t.Errorf("two requests took %v with a 100ms Redis timeout", took)
	}
}

func TestBodyLimit(t *testing.T) {
	needRedis(t)
	p := newTestProxy(t, testSettings(), rdb, newSecret(t))
	const ip = "203.0.113.7"
	post := func(size int, declared bool) *httptest.ResponseRecorder {
		req := newRequest(http.MethodPost, "/api/v1/links", ip, strings.NewReader(strings.Repeat("a", size)))
		if !declared {
			req.ContentLength = -1
		}
		return serve(p.h, req)
	}

	rec := post(64, true)
	wantStatus(t, rec, http.StatusOK)
	if got := len(readSeen(t, rec).Body); got != 64 {
		t.Errorf("upstream got %d bytes, want 64", got)
	}
	wantOwnBody(t, post(65, true), http.StatusRequestEntityTooLarge, bodyTooLarge)
	wantOwnBody(t, post(65, false), http.StatusRequestEntityTooLarge, bodyTooLarge)
	if p.calls.Load() != 1 {
		t.Errorf("upstream got %d requests, want only the one under the cap", p.calls.Load())
	}
	// Create allows 3, and the two refused bodies still spent their tokens.
	wantStatus(t, post(1, true), http.StatusTooManyRequests)
}

func TestUpstreamUnreachableGets502(t *testing.T) {
	needRedis(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	h, _, logs, _ := build(t, testSettings(), rdb, newSecret(t), &url.URL{Scheme: "http", Host: addr})

	rec := serve(h, newRequest(http.MethodGet, "/abc1234", "203.0.113.7", nil))
	wantOwnBody(t, rec, http.StatusBadGateway, bodyBadGateway)
	if !strings.Contains(logs.String(), `"decision":"upstream_error"`) || !strings.Contains(logs.String(), `"status":502`) {
		t.Errorf("logs = %s, want an upstream_error line with status 502", logs)
	}
	if strings.Contains(logs.String(), addr) {
		t.Errorf("logs show the upstream address: %s", logs)
	}
}

func TestSlowUpstreamGets504(t *testing.T) {
	needRedis(t)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(5 * time.Second):
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(slow.Close)
	u, _ := url.Parse(slow.URL)
	s := testSettings()
	s.Upstream.ResponseHeaderTimeout = 200 * time.Millisecond
	h, _, _, _ := build(t, s, rdb, newSecret(t), u)

	start := time.Now()
	rec := serve(h, newRequest(http.MethodGet, "/abc1234", "203.0.113.7", nil))
	wantOwnBody(t, rec, http.StatusGatewayTimeout, bodyGatewayTimeout)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %v with a 200ms upstream timeout", took)
	}
}

// Logs carry rule, decision, method and status only (SPEC 6.11).
func TestLogsNeverHoldPathQueryOrIP(t *testing.T) {
	needRedis(t)
	const ip = "203.0.113.77"
	target := "/api/v1/manage/SECRETTOKEN123?q=QUERYVALUE"
	p := newTestProxy(t, testSettings(), rdb, newSecret(t))
	for range 5 {
		wantStatus(t, p.do(http.MethodGet, target, ip), http.StatusOK)
	}
	if p.logs.Len() != 0 {
		t.Errorf("allowed requests were logged: %s", p.logs)
	}
	wantStatus(t, p.do(http.MethodGet, target, ip), http.StatusTooManyRequests)

	down := newTestProxy(t, testSettings(), offlineRedis(t), newSecret(t))
	wantStatus(t, down.do(http.MethodGet, target, ip), http.StatusOK)
	wantStatus(t, down.do(http.MethodPost, "/api/v1/admin/login?user=QUERYVALUE", ip), http.StatusServiceUnavailable)

	id, _ := p.hasher.Key(netip.MustParseAddr(ip))
	downID, _ := down.hasher.Key(netip.MustParseAddr(ip))
	logs := p.logs.String() + down.logs.String()
	for _, secret := range []string{"SECRETTOKEN123", "QUERYVALUE", "/api/", ip, id, downID} {
		if strings.Contains(logs, secret) {
			t.Errorf("logs contain %q: %s", secret, logs)
		}
	}
	allowed := map[string]bool{"time": true, "level": true, "msg": true, "rule": true, "decision": true, "method": true, "status": true}
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	if len(lines) != 3 {
		t.Errorf("got %d log lines, want 3 (denied, fail_open, fail_closed): %s", len(lines), logs)
	}
	for _, line := range lines {
		var fields map[string]any
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		for k := range fields {
			if !allowed[k] {
				t.Errorf("log line has field %q: %s", k, line)
			}
		}
	}
}

// Two proxies sharing Redis, as behind NGINX, never let more through than
// the limit between them. Run with -race in CI.
func TestTwoProxiesNeverExceedTheLimit(t *testing.T) {
	needRedis(t)
	s := testSettings()
	s.Rules[config.RuleCreate] = config.Rule{Algorithm: config.AlgTokenBucket, Burst: 10, Rate: 1, Per: time.Hour, Fail: config.FailOpen}
	secret := newSecret(t)
	proxies := []*testProxy{newTestProxy(t, s, rdb, secret), newTestProxy(t, s, rdb, secret)}

	var allowed atomic.Int32
	var wg sync.WaitGroup
	for _, p := range proxies {
		for range 30 {
			wg.Go(func() {
				if p.do(http.MethodPost, "/api/v1/links", "203.0.113.7").Code == http.StatusOK {
					allowed.Add(1)
				}
			})
		}
	}
	wg.Wait()
	if got := allowed.Load(); got != 10 {
		t.Errorf("%d requests allowed across two proxies, want exactly 10", got)
	}
}

func TestClientGoneGetsNoReply(t *testing.T) {
	p := newTestProxy(t, testSettings(), offlineRedis(t), newSecret(t))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := newRequest(http.MethodPost, "/api/v1/admin/login", "203.0.113.7", nil).WithContext(ctx)
	rec := serve(p.h, req)
	if rec.Body.Len() != 0 || p.calls.Load() != 0 || p.logs.Len() != 0 {
		t.Errorf("cancelled request got body %q, %d upstream calls, logs %q", rec.Body, p.calls.Load(), p.logs)
	}
}

func TestNewHandlerRefusesBadInput(t *testing.T) {
	hasher, err := identity.NewHasher(newSecret(t))
	if err != nil {
		t.Fatal(err)
	}
	u := &url.URL{Scheme: "http", Host: "shortlink:8530"}
	logger := slog.New(slog.DiscardHandler)
	c := offlineRedis(t)

	noDefault := testSettings()
	delete(noDefault.Rules, config.RuleDefault)
	badAlg := testSettings()
	badAlg.Rules[config.RuleCreate] = config.Rule{Algorithm: "leaky_bucket", Limit: 1, Per: time.Minute, Fail: config.FailOpen}
	zeroBurst := testSettings()
	zeroBurst.Rules[config.RuleCreate] = config.Rule{Algorithm: config.AlgTokenBucket, Rate: 1, Per: time.Minute, Fail: config.FailOpen}

	tests := []struct {
		name   string
		build  func() (*Handler, error)
		reason string
	}{
		{"no hasher", func() (*Handler, error) { return NewHandler(testSettings(), nil, c, u, logger, NewMetrics()) }, "required"},
		{"no upstream", func() (*Handler, error) { return NewHandler(testSettings(), hasher, c, nil, logger, NewMetrics()) }, "required"},
		{"no logger", func() (*Handler, error) { return NewHandler(testSettings(), hasher, c, u, nil, NewMetrics()) }, "required"},
		{"no metrics", func() (*Handler, error) { return NewHandler(testSettings(), hasher, c, u, logger, nil) }, "required"},
		{"no default rule", func() (*Handler, error) { return NewHandler(noDefault, hasher, c, u, logger, NewMetrics()) }, "default"},
		{"unknown algorithm", func() (*Handler, error) { return NewHandler(badAlg, hasher, c, u, logger, NewMetrics()) }, "leaky_bucket"},
		{"zero burst", func() (*Handler, error) { return NewHandler(zeroBurst, hasher, c, u, logger, NewMetrics()) }, "create"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, err := tt.build()
			if err == nil || h != nil || !strings.Contains(err.Error(), tt.reason) {
				t.Errorf("NewHandler = %v, %v; want an error mentioning %q", h, err, tt.reason)
			}
		})
	}
}
