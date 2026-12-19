package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/PjnSai/ratelimit/internal/config"
	"github.com/PjnSai/ratelimit/internal/identity"
	"github.com/PjnSai/ratelimit/limiter"
)

// Bodies the proxy writes itself (SPEC 6.2).
const (
	bodyBadRequest     = `{"error":"bad_request"}`
	bodyNotFound       = `{"error":"not_found"}`
	bodyTooLarge       = `{"error":"too_large"}`
	bodyUnavailable    = `{"error":"unavailable"}`
	bodyBadGateway     = `{"error":"bad_gateway"}`
	bodyGatewayTimeout = `{"error":"gateway_timeout"}`
)

// Decisions as they appear in logs.
const (
	decisionAllowed    = "allowed"
	decisionDenied     = "denied"
	decisionFailOpen   = "fail_open"
	decisionFailClosed = "fail_closed"
	decisionUpstream   = "upstream_error"
)

// failClosedRetryAfter is what a fail-closed rule tells clients while Redis
// can't be reached (SPEC 6.2).
const failClosedRetryAfter = "5"

type rule struct {
	name       string
	lim        limiter.Limiter
	failClosed bool
}

// forward travels with a request from ServeHTTP to the ReverseProxy hooks.
type forward struct {
	rule     string
	clientIP netip.Addr
	decision *limiter.Decision // nil when the rule failed open
}

type forwardKey struct{}

// Handler limits each request by its rule and passes the ones allowed on to
// shortlink.
type Handler struct {
	rules        map[string]rule
	hops         int
	hasher       *identity.Hasher
	redisTimeout time.Duration
	maxBody      int64
	proxy        *httputil.ReverseProxy
	log          *slog.Logger
	metrics      *Metrics
}

// NewHandler builds one limiter per rule, all on rdb. Two handlers given the
// same Redis and the same secret count each client together.
func NewHandler(s config.Settings, hasher *identity.Hasher, rdb redis.Scripter, upstream *url.URL, logger *slog.Logger, m *Metrics) (*Handler, error) {
	if hasher == nil || upstream == nil || logger == nil || m == nil {
		return nil, errors.New("proxy: hasher, upstream, logger and metrics are required")
	}
	h := &Handler{
		rules:        make(map[string]rule, len(s.Rules)),
		hops:         s.TrustProxyHops,
		hasher:       hasher,
		redisTimeout: s.RedisTimeout,
		maxBody:      s.MaxBodyBytes,
		log:          logger,
		metrics:      m,
	}
	for name, r := range s.Rules {
		lim, err := newLimiter(rdb, r)
		if err != nil {
			return nil, fmt.Errorf("proxy: rule %s: %w", name, err)
		}
		h.rules[name] = rule{name: name, lim: lim, failClosed: r.Fail == config.FailClosed}
		m.initRule(name)
	}
	if _, ok := h.rules[config.RuleDefault]; !ok {
		return nil, errors.New("proxy: the default rule is required")
	}
	h.proxy = &httputil.ReverseProxy{
		Rewrite:        func(pr *httputil.ProxyRequest) { rewrite(pr, upstream) },
		Transport:      newTransport(s.Upstream),
		ModifyResponse: replaceRateHeaders,
		ErrorHandler:   h.upstreamError,
		ErrorLog:       slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	return h, nil
}

func newLimiter(rdb redis.Scripter, r config.Rule) (limiter.Limiter, error) {
	switch r.Algorithm {
	case config.AlgTokenBucket:
		return limiter.NewTokenBucket(rdb, r.Burst, r.Rate, r.Per)
	case config.AlgSlidingLog:
		return limiter.NewSlidingLog(rdb, r.Limit, r.Per)
	case config.AlgFixedWindow:
		return limiter.NewFixedWindow(rdb, r.Limit, r.Per)
	}
	return nil, fmt.Errorf("unknown algorithm %q", r.Algorithm)
}

func newTransport(u config.Upstream) *http.Transport {
	// Proxy is left unset, so HTTP_PROXY and similar settings in the
	// environment are ignored and requests only ever go to UPSTREAM_URL.
	// Pool sizes are Go's defaults, except more idle connections per host
	// because every request goes to the same one.
	return &http.Transport{
		DialContext:           (&net.Dialer{Timeout: u.DialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   u.DialTimeout,
		ResponseHeaderTimeout: u.ResponseHeaderTimeout,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   100,
		IdleConnTimeout:       90 * time.Second,
	}
}

// ServeHTTP follows the order in SPEC 5: path checks, rule, client, limit,
// then forward.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, err := Route(r.Method, r.URL)
	if errors.Is(err, ErrOpsPath) {
		writeJSON(w, http.StatusNotFound, bodyNotFound)
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, bodyBadRequest)
		return
	}
	ip, err := identity.ClientIP(r, h.hops)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, bodyBadRequest)
		return
	}
	id, err := h.hasher.Key(ip)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, bodyBadRequest)
		return
	}
	rl, ok := h.rules[name]
	if !ok {
		// Only default has to be in the rules file. A route whose rule isn't
		// listed is counted under default.
		rl = h.rules[config.RuleDefault]
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.redisTimeout)
	start := time.Now()
	d, err := rl.lim.Allow(ctx, "rl:"+rl.name+":"+id)
	cancel()
	h.metrics.checkDuration.WithLabelValues(rl.name).Observe(time.Since(start).Seconds())
	if err != nil && r.Context().Err() == nil {
		h.metrics.redisErrors.WithLabelValues(rl.name).Inc()
	}
	switch {
	case r.Context().Err() != nil:
		// The client has gone, so there's no one to answer.
		return
	case err != nil && rl.failClosed:
		h.metrics.requests.WithLabelValues(rl.name, decisionFailClosed).Inc()
		h.logRequest(r, slog.LevelWarn, rl.name, decisionFailClosed, http.StatusServiceUnavailable)
		w.Header().Set("Retry-After", failClosedRetryAfter)
		writeJSON(w, http.StatusServiceUnavailable, bodyUnavailable)
	case err != nil:
		h.metrics.requests.WithLabelValues(rl.name, decisionFailOpen).Inc()
		h.metrics.failOpen.WithLabelValues(rl.name).Inc()
		h.logRequest(r, slog.LevelWarn, rl.name, decisionFailOpen, 0)
		h.forward(w, r, forward{rule: rl.name, clientIP: ip})
	case !d.Allowed:
		retry := retryAfterSeconds(d.RetryAfter)
		setRateHeaders(w.Header(), d)
		w.Header().Set("Retry-After", strconv.FormatInt(retry, 10))
		writeJSON(w, http.StatusTooManyRequests, fmt.Sprintf(`{"error":"rate_limited","retry_after":%d}`, retry))
		h.metrics.requests.WithLabelValues(rl.name, decisionDenied).Inc()
		h.logRequest(r, slog.LevelInfo, rl.name, decisionDenied, http.StatusTooManyRequests)
	default:
		h.metrics.requests.WithLabelValues(rl.name, decisionAllowed).Inc()
		h.forward(w, r, forward{rule: rl.name, clientIP: ip, decision: &d})
	}
}

// forward checks the body size and hands the request to the ReverseProxy.
// It runs after the limit check, so oversized requests still spend tokens.
func (h *Handler) forward(w http.ResponseWriter, r *http.Request, f forward) {
	if r.ContentLength > h.maxBody {
		writeJSON(w, http.StatusRequestEntityTooLarge, bodyTooLarge)
		return
	}
	// Bodies are capped at max_body_bytes, so reading the whole body first
	// is the simplest way to refuse one that's too big before any of it
	// reaches shortlink, whether or not the client declared its length.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.maxBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge, bodyTooLarge)
		} else {
			writeJSON(w, http.StatusBadRequest, bodyBadRequest)
		}
		return
	}
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	r.Body = http.NoBody
	if len(body) > 0 {
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	h.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), forwardKey{}, f)))
}

// rewrite sends the request to shortlink. Before it runs, ReverseProxy has
// already dropped the client's Forwarded and X-Forwarded-* headers. X-Real-IP
// can also claim a client address, so it goes too, and Forwarded is deleted
// again in case that default ever changes. Shortlink only sees the address
// worked out here.
func rewrite(pr *httputil.ProxyRequest, upstream *url.URL) {
	pr.SetURL(upstream)
	pr.Out.Header.Del("Forwarded")
	pr.Out.Header.Del("X-Real-IP")
	if f, ok := pr.In.Context().Value(forwardKey{}).(forward); ok {
		pr.Out.Header.Set("X-Forwarded-For", f.clientIP.String())
	}
}

// replaceRateHeaders drops any X-RateLimit-* shortlink sent, so clients only
// see the proxy's numbers, and adds ours unless the rule failed open.
func replaceRateHeaders(resp *http.Response) error {
	for k := range resp.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-ratelimit-") {
			delete(resp.Header, k)
		}
	}
	if f, ok := resp.Request.Context().Value(forwardKey{}).(forward); ok && f.decision != nil {
		setRateHeaders(resp.Header, *f.decision)
	}
	return nil
}

// upstreamError answers when shortlink can't be reached (502) or doesn't
// reply in time (504). The error itself isn't shown or logged, so no
// internal address leaks.
func (h *Handler) upstreamError(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return
	}
	status, body := http.StatusBadGateway, bodyBadGateway
	var op *net.OpError
	var ne net.Error
	isDial := errors.As(err, &op) && op.Op == "dial"
	if !isDial && errors.As(err, &ne) && ne.Timeout() {
		status, body = http.StatusGatewayTimeout, bodyGatewayTimeout
	}
	h.metrics.upstreamErrors.Inc()
	f, _ := r.Context().Value(forwardKey{}).(forward)
	h.logRequest(r, slog.LevelWarn, f.rule, decisionUpstream, status)
	writeJSON(w, status, body)
}

// logRequest writes the only fields SPEC 6.11 allows. Never the path (manage
// URLs hold a secret token), query, IP or hash. A status of 0 is left out.
func (h *Handler) logRequest(r *http.Request, level slog.Level, ruleName, decision string, status int) {
	attrs := []slog.Attr{
		slog.String("rule", ruleName),
		slog.String("decision", decision),
		slog.String("method", r.Method),
	}
	if status != 0 {
		attrs = append(attrs, slog.Int("status", status))
	}
	h.log.LogAttrs(r.Context(), level, "request", attrs...)
}

func setRateHeaders(hdr http.Header, d limiter.Decision) {
	hdr.Set("X-RateLimit-Limit", strconv.Itoa(d.Limit))
	hdr.Set("X-RateLimit-Remaining", strconv.Itoa(max(d.Remaining, 0)))
	// Rounded up, so a client that waits until then is never early.
	hdr.Set("X-RateLimit-Reset", strconv.FormatInt((d.Reset.UnixMilli()+999)/1000, 10))
}

// retryAfterSeconds rounds up and is at least 1 (SPEC 6.2).
func retryAfterSeconds(d time.Duration) int64 {
	return max(int64((d+time.Second-1)/time.Second), 1)
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	hdr := w.Header()
	hdr.Set("Content-Type", "application/json")
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body+"\n")
}
