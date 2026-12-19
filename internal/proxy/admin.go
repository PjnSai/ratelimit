package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/redis/go-redis/v9"

	"github.com/PjnSai/ratelimit/internal/config"
)

// NewAdmin serves the operator endpoints in SPEC 6.7. All are read-only and
// GET only (the mux answers other methods with 405), and none shows a secret
// or anything about a client.
func NewAdmin(s config.Settings, m *Metrics, rdb *redis.Client) (http.Handler, error) {
	if m == nil || rdb == nil {
		return nil, errors.New("proxy: metrics and Redis client are required")
	}
	rules, err := rulesJSON(s.Rules)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `{"status":"ok"}`)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), s.RedisTimeout)
		defer cancel()
		if err := rdb.Ping(ctx).Err(); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, `{"status":"redis_unavailable"}`)
			return
		}
		writeJSON(w, http.StatusOK, `{"status":"ready"}`)
	})
	mux.Handle("GET /metrics", m.Handler())
	mux.HandleFunc("GET /rules", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, rules)
	})
	return mux, nil
}

type ruleView struct {
	Algorithm string `json:"algorithm"`
	Limit     int    `json:"limit,omitempty"`
	Burst     int    `json:"burst,omitempty"`
	Rate      int    `json:"rate,omitempty"`
	Per       string `json:"per"`
	Fail      string `json:"fail"`
}

// rulesJSON is worked out once at startup, since rules only change with a
// restart.
func rulesJSON(rules map[string]config.Rule) (string, error) {
	view := make(map[string]ruleView, len(rules))
	for name, r := range rules {
		view[name] = ruleView{Algorithm: r.Algorithm, Limit: r.Limit, Burst: r.Burst, Rate: r.Rate, Per: r.Per.String(), Fail: r.Fail}
	}
	b, err := json.Marshal(struct {
		Rules map[string]ruleView `json:"rules"`
	}{view})
	return string(b), err
}
