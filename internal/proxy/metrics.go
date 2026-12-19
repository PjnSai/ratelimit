package proxy

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
)

// memoryWarnRatio is the share of Redis's maxmemory that gets a warning in
// the log (SPEC 6.9).
const memoryWarnRatio = 0.8

// Metrics holds the counters in SPEC 6.9 in its own registry. Labels only
// ever carry a rule name and a decision, never anything about the client.
type Metrics struct {
	reg            *prometheus.Registry
	requests       *prometheus.CounterVec
	checkDuration  *prometheus.HistogramVec
	redisErrors    *prometheus.CounterVec
	failOpen       *prometheus.CounterVec
	upstreamErrors prometheus.Counter

	// Last values read from Redis INFO.
	usedMemory atomic.Uint64
	maxMemory  atomic.Uint64
	evicted    atomic.Uint64
}

func NewMetrics() *Metrics {
	m := &Metrics{reg: prometheus.NewRegistry()}
	m.requests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ratelimit_requests_total",
		Help: "Requests checked against a rule, by decision.",
	}, []string{"rule", "decision"})
	m.checkDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "ratelimit_check_duration_seconds",
		Help: "Time taken by the Redis check for each request.",
		// Redis checks take about a millisecond; the top bucket is the
		// largest redis_timeout allowed.
		Buckets: []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5},
	}, []string{"rule"})
	m.redisErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ratelimit_redis_errors_total",
		Help: "Redis checks that failed or timed out.",
	}, []string{"rule"})
	m.failOpen = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ratelimit_fail_open_total",
		Help: "Requests let through unchecked because Redis failed.",
	}, []string{"rule"})
	m.upstreamErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "ratelimit_upstream_errors_total",
		Help: "Requests shortlink couldn't answer (502 or 504).",
	})
	gauge := func(name, help string, v *atomic.Uint64) prometheus.Collector {
		return prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: name, Help: help}, func() float64 { return float64(v.Load()) })
	}
	evicted := prometheus.NewCounterFunc(prometheus.CounterOpts{
		Name: "ratelimit_redis_evicted_keys_total",
		Help: "Keys Redis evicted to stay under maxmemory, from the last INFO read.",
	}, func() float64 { return float64(m.evicted.Load()) })
	m.reg.MustRegister(
		collectors.NewGoCollector(),
		m.requests, m.checkDuration, m.redisErrors, m.failOpen, m.upstreamErrors,
		gauge("ratelimit_redis_used_memory_bytes", "Redis used_memory from the last INFO read.", &m.usedMemory),
		gauge("ratelimit_redis_maxmemory_bytes", "Redis maxmemory from the last INFO read.", &m.maxMemory),
		evicted,
	)
	return m
}

// Handler serves the registry in Prometheus's text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}

// initRule creates a rule's series at zero, so a dashboard shows 0 rather
// than no data before the first request.
func (m *Metrics) initRule(rule string) {
	for _, d := range []string{decisionAllowed, decisionDenied, decisionFailOpen, decisionFailClosed} {
		m.requests.WithLabelValues(rule, d)
	}
	m.checkDuration.WithLabelValues(rule)
	m.redisErrors.WithLabelValues(rule)
	m.failOpen.WithLabelValues(rule)
}

// PollRedis reads Redis's memory use and evictions now and then every
// interval until ctx ends, and warns when memory passes 80% of maxmemory.
func (m *Metrics) PollRedis(ctx context.Context, rdb *redis.Client, every, timeout time.Duration, logger *slog.Logger) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if err := m.readRedisInfo(ctx, rdb, timeout); err != nil {
			if ctx.Err() == nil {
				logger.Warn("reading Redis INFO failed", "error", err.Error())
			}
		} else if used, limit := m.usedMemory.Load(), m.maxMemory.Load(); memoryHigh(used, limit) {
			logger.Warn("Redis memory is above 80% of maxmemory", "used_bytes", used, "maxmemory_bytes", limit)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (m *Metrics) readRedisInfo(ctx context.Context, rdb *redis.Client, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	info, err := rdb.Info(ctx, "memory", "stats").Result()
	if err != nil {
		return err
	}
	fields := parseInfo(info)
	var vals [3]uint64
	for i, k := range []string{"used_memory", "maxmemory", "evicted_keys"} {
		v, err := strconv.ParseUint(fields[k], 10, 64)
		if err != nil {
			return fmt.Errorf("redis INFO field %s: %w", k, err)
		}
		vals[i] = v
	}
	m.usedMemory.Store(vals[0])
	m.maxMemory.Store(vals[1])
	m.evicted.Store(vals[2])
	return nil
}

// parseInfo reads INFO's "key:value" lines; section headers start with #.
func parseInfo(info string) map[string]string {
	fields := make(map[string]string)
	for line := range strings.Lines(info) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && !strings.HasPrefix(k, "#") {
			fields[k] = v
		}
	}
	return fields
}

// memoryHigh is false when maxmemory is 0, which means Redis has no limit.
func memoryHigh(used, limit uint64) bool {
	return limit > 0 && float64(used) >= memoryWarnRatio*float64(limit)
}
