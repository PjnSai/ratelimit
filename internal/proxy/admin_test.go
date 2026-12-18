package proxy

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func newAdmin(t *testing.T, c *redis.Client) http.Handler {
	t.Helper()
	// Rule series are created by NewHandler in the real service; do the same
	// here so /metrics looks as it does when running.
	m := NewMetrics()
	for name := range testSettings().Rules {
		m.initRule(name)
	}
	a, err := NewAdmin(testSettings(), m, c)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAdminHealthz(t *testing.T) {
	wantOwnBody(t, serve(newAdmin(t, offlineRedis(t)), newRequest(http.MethodGet, "/healthz", "", nil)), http.StatusOK, `{"status":"ok"}`)
}

func TestAdminReadyz(t *testing.T) {
	needRedis(t)
	wantOwnBody(t, serve(newAdmin(t, rdb), newRequest(http.MethodGet, "/readyz", "", nil)), http.StatusOK, `{"status":"ready"}`)
}

func TestAdminReadyzWithRedisDown(t *testing.T) {
	start := time.Now()
	rec := serve(newAdmin(t, offlineRedis(t)), newRequest(http.MethodGet, "/readyz", "", nil))
	wantOwnBody(t, rec, http.StatusServiceUnavailable, `{"status":"redis_unavailable"}`)
	if took := time.Since(start); took > time.Second {
		t.Errorf("readyz took %v", took)
	}
}

func TestAdminMetrics(t *testing.T) {
	rec := serve(newAdmin(t, offlineRedis(t)), newRequest(http.MethodGet, "/metrics", "", nil))
	wantStatus(t, rec, http.StatusOK)
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want Prometheus text", ct)
	}
	if !strings.Contains(rec.Body.String(), "ratelimit_requests_total") {
		t.Error("metrics have no ratelimit_requests_total")
	}
}

func TestAdminRules(t *testing.T) {
	rec := serve(newAdmin(t, offlineRedis(t)), newRequest(http.MethodGet, "/rules", "", nil))
	wantStatus(t, rec, http.StatusOK)
	var got struct {
		Rules map[string]ruleView `json:"rules"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("rules body %q: %v", rec.Body.String(), err)
	}
	s := testSettings()
	if len(got.Rules) != len(s.Rules) {
		t.Errorf("got %d rules, want %d", len(got.Rules), len(s.Rules))
	}
	want := ruleView{Algorithm: "token_bucket", Burst: 2, Rate: 1, Per: "1h0m0s", Fail: "open"}
	if got.Rules["redirect"] != want {
		t.Errorf("redirect = %+v, want %+v", got.Rules["redirect"], want)
	}
	if got.Rules["admin_login"].Fail != "closed" || got.Rules["admin_login"].Limit != 2 {
		t.Errorf("admin_login = %+v", got.Rules["admin_login"])
	}
}

func TestAdminIsGetOnly(t *testing.T) {
	a := newAdmin(t, offlineRedis(t))
	for _, path := range []string{"/healthz", "/readyz", "/metrics", "/rules"} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			if rec := serve(a, newRequest(method, path, "", nil)); rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d, want 405", method, path, rec.Code)
			}
		}
	}
}

func TestAdminUnknownPath(t *testing.T) {
	a := newAdmin(t, offlineRedis(t))
	for _, path := range []string{"/", "/rules/x", "/debug/pprof/", "/healthz/"} {
		if rec := serve(a, newRequest(http.MethodGet, path, "", nil)); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}

func TestNewAdminNeedsMetricsAndRedis(t *testing.T) {
	if _, err := NewAdmin(testSettings(), nil, offlineRedis(t)); err == nil {
		t.Error("no error without metrics")
	}
	if _, err := NewAdmin(testSettings(), NewMetrics(), nil); err == nil {
		t.Error("no error without a Redis client")
	}
}
