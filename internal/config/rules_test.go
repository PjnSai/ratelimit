package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// validRules uses all three algorithms. Test cases change one thing in it.
const validRules = `
defaults:
  redis_timeout: 50ms
  trust_proxy_hops: 1
  max_body_bytes: 16384
  server:
    read_header_timeout: 5s
    read_timeout: 10s
    write_timeout: 10s
    idle_timeout: 60s
    shutdown_timeout: 10s
    max_header_bytes: 8192
  upstream: {dial_timeout: 2s, response_header_timeout: 8s}
  rules:
    admin_login: {algorithm: sliding_log, limit: 5, per: 15m, fail: closed}
    create: {algorithm: token_bucket, burst: 10, rate: 60, per: 1h, fail: open}
    manage: {algorithm: fixed_window, limit: 100, per: 1m, fail: open}
    default: {algorithm: token_bucket, burst: 60, rate: 300, per: 1m, fail: open}
production:
  rules:
    create: {burst: 3, rate: 10}
`

// edit replaces old with replacement in validRules. It fails the test if old
// isn't there, so a case can never end up testing the unchanged file.
func edit(t *testing.T, old, replacement string) string {
	t.Helper()
	if !strings.Contains(validRules, old) {
		t.Fatalf("validRules has no %q", old)
	}
	return strings.Replace(validRules, old, replacement, 1)
}

func TestParseLocal(t *testing.T) {
	s, err := parseRules([]byte(validRules), EnvLocal)
	if err != nil {
		t.Fatalf("parseRules: %v", err)
	}
	if s.RedisTimeout != 50*time.Millisecond {
		t.Errorf("RedisTimeout = %v, want 50ms", s.RedisTimeout)
	}
	if s.TrustProxyHops != 1 {
		t.Errorf("TrustProxyHops = %d, want 1", s.TrustProxyHops)
	}
	if s.MaxBodyBytes != 16384 {
		t.Errorf("MaxBodyBytes = %d, want 16384", s.MaxBodyBytes)
	}
	wantServer := Server{
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		ShutdownTimeout:   10 * time.Second,
		MaxHeaderBytes:    8192,
	}
	if s.Server != wantServer {
		t.Errorf("Server = %+v, want %+v", s.Server, wantServer)
	}
	wantUpstream := Upstream{DialTimeout: 2 * time.Second, ResponseHeaderTimeout: 8 * time.Second}
	if s.Upstream != wantUpstream {
		t.Errorf("Upstream = %+v, want %+v", s.Upstream, wantUpstream)
	}
	wantRules := map[string]Rule{
		"admin_login": {Algorithm: AlgSlidingLog, Limit: 5, Per: 15 * time.Minute, Fail: FailClosed},
		"create":      {Algorithm: AlgTokenBucket, Burst: 10, Rate: 60, Per: time.Hour, Fail: FailOpen},
		"manage":      {Algorithm: AlgFixedWindow, Limit: 100, Per: time.Minute, Fail: FailOpen},
		"default":     {Algorithm: AlgTokenBucket, Burst: 60, Rate: 300, Per: time.Minute, Fail: FailOpen},
	}
	compareRules(t, s.Rules, wantRules)
}

func TestProductionOverridesOnlyWhatItSets(t *testing.T) {
	s, err := parseRules([]byte(validRules), EnvProduction)
	if err != nil {
		t.Fatalf("parseRules: %v", err)
	}
	want := Rule{Algorithm: AlgTokenBucket, Burst: 3, Rate: 10, Per: time.Hour, Fail: FailOpen}
	if s.Rules["create"] != want {
		t.Errorf("create = %+v, want %+v", s.Rules["create"], want)
	}
	if s.Rules["default"].Burst != 60 {
		t.Errorf("default burst = %d, want the default 60 kept", s.Rules["default"].Burst)
	}
	if s.RedisTimeout != 50*time.Millisecond {
		t.Errorf("RedisTimeout = %v, want the default 50ms kept", s.RedisTimeout)
	}
}

func TestLocalIgnoresProductionSection(t *testing.T) {
	s, err := parseRules([]byte(validRules), EnvLocal)
	if err != nil {
		t.Fatalf("parseRules: %v", err)
	}
	if got := s.Rules["create"]; got.Burst != 10 || got.Rate != 60 {
		t.Errorf("create = %+v, want burst 10 and rate 60 from defaults", got)
	}
}

func TestParseRejects(t *testing.T) {
	tests := []struct {
		name        string
		old, new    string
		want        error
		wantMention string
	}{
		// Strict decoding
		{"unknown top-level key", "production:\n", "staging: {}\nproduction:\n", ErrBadYAML, "staging"},
		{"typo in a rule field", "burst: 10, rate: 60", "brust: 10, rate: 60", ErrBadYAML, "brust"},
		{"typo in a server timeout", "read_timeout: 10s", "read_timout: 10s", ErrBadYAML, "read_timout"},
		{"algorithm changed in production", "create: {burst: 3, rate: 10}", "create: {algorithm: fixed_window}", ErrBadYAML, "algorithm"},
		{"fail mode changed in production", "create: {burst: 3, rate: 10}", "create: {fail: closed}", ErrBadYAML, "fail"},
		{"rule defined twice", "    default: {", "    default: {algorithm: token_bucket, burst: 1, rate: 1, per: 1m, fail: open}\n    default: {", ErrBadYAML, "default"},
		{"second YAML document", "create: {burst: 3, rate: 10}\n", "create: {burst: 3, rate: 10}\n---\ndefaults: {}\n", ErrBadYAML, "one YAML document"},
		{"number instead of a duration", "per: 15m", "per: 900", ErrBadYAML, "900"},
		{"duration that doesn't parse", "redis_timeout: 50ms", "redis_timeout: fast", ErrBadYAML, "fast"},

		// Rule names
		{"unknown rule name", "    create: {algorithm", "    crete: {algorithm", ErrUnknownRule, "rules.crete"},
		{"no default rule", "    default: {algorithm: token_bucket, burst: 60, rate: 300, per: 1m, fail: open}\n", "", ErrNoDefaultRule, "default"},

		// Fail mode
		{"fail mode missing", ", fail: closed}", "}", ErrNoFailMode, "rules.admin_login"},
		{"fail mode misspelt", "fail: closed", "fail: close", ErrBadFailMode, `"close"`},

		// Algorithm and its fields
		{"unknown algorithm", "algorithm: sliding_log", "algorithm: leaky_bucket", ErrUnknownAlgorithm, "leaky_bucket"},
		{"algorithm missing", "algorithm: sliding_log, ", "", ErrUnknownAlgorithm, "rules.admin_login"},
		{"limit on a token bucket", "burst: 60, rate: 300", "limit: 5, burst: 60, rate: 300", ErrWrongField, "rules.default: limit"},
		{"burst on a sliding log", "limit: 5,", "limit: 5, burst: 5,", ErrWrongField, "rules.admin_login: burst"},
		{"rate on a fixed window", "limit: 100,", "limit: 100, rate: 5,", ErrWrongField, "rules.manage: rate"},

		// Zero or negative values
		{"zero burst", "burst: 60, rate: 300", "burst: 0, rate: 300", ErrNotPositive, "rules.default: burst"},
		{"negative rate", "burst: 60, rate: 300", "burst: 60, rate: -300", ErrNotPositive, "rules.default: rate"},
		{"zero sliding log limit", "limit: 5", "limit: 0", ErrNotPositive, "rules.admin_login: limit"},
		{"negative fixed window limit", "limit: 100", "limit: -1", ErrNotPositive, "rules.manage: limit"},
		{"zero redis timeout", "redis_timeout: 50ms", "redis_timeout: 0s", ErrNotPositive, "redis_timeout"},
		{"zero body cap", "max_body_bytes: 16384", "max_body_bytes: 0", ErrNotPositive, "max_body_bytes"},
		{"zero server timeout", "read_header_timeout: 5s", "read_header_timeout: 0s", ErrNotPositive, "server.read_header_timeout"},
		{"missing server timeout", "    shutdown_timeout: 10s\n", "", ErrNotPositive, "server.shutdown_timeout"},
		{"zero header cap", "max_header_bytes: 8192", "max_header_bytes: 0", ErrNotPositive, "server.max_header_bytes"},
		{"no upstream section", "  upstream: {dial_timeout: 2s, response_header_timeout: 8s}\n", "", ErrNotPositive, "upstream.dial_timeout"},
		{"zero dial timeout", "dial_timeout: 2s", "dial_timeout: 0s", ErrNotPositive, "upstream.dial_timeout"},
		{"zero upstream response timeout", "response_header_timeout: 8s", "response_header_timeout: 0s", ErrNotPositive, "upstream.response_header_timeout"},
		{"typo in upstream", "dial_timeout: 2s", "dail_timeout: 2s", ErrBadYAML, "dail_timeout"},

		// per range
		{"per missing", ", per: 15m", "", ErrPerRange, "rules.admin_login"},
		{"per under 1s", "per: 15m", "per: 999ms", ErrPerRange, "999ms"},
		{"per over 24h", "per: 1h", "per: 24h1s", ErrPerRange, "24h0m1s"},
		{"negative per", "per: 15m", "per: -15m", ErrPerRange, "rules.admin_login"},

		// Caps
		{"burst above rate x 10", "burst: 60, rate: 300", "burst: 3001, rate: 300", ErrBurstTooHigh, "rules.default"},
		{"sliding log limit above 1000", "limit: 5", "limit: 1001", ErrLogLimitTooHigh, "rules.admin_login"},
		{"redis timeout above 500ms", "redis_timeout: 50ms", "redis_timeout: 501ms", ErrRedisTimeout, "redis_timeout"},
		{"two trusted hops", "trust_proxy_hops: 1", "trust_proxy_hops: 2", ErrTrustProxyHops, "trust_proxy_hops"},
		{"negative trusted hops", "trust_proxy_hops: 1", "trust_proxy_hops: -1", ErrTrustProxyHops, "trust_proxy_hops"},
		{"header cap above 64KB", "max_header_bytes: 8192", "max_header_bytes: 65537", ErrHeadersTooBig, "server.max_header_bytes"},
		{"upstream wait as long as the write timeout", "response_header_timeout: 8s", "response_header_timeout: 10s", ErrUpstreamTimeout, "upstream.response_header_timeout"},
		{"upstream wait longer than the write timeout", "response_header_timeout: 8s", "response_header_timeout: 1m", ErrUpstreamTimeout, "upstream.response_header_timeout"},

		// Production overrides, checked even when loading local
		{"override for a rule that doesn't exist", "create: {burst: 3, rate: 10}", "create: {burst: 3, rate: 10}\n    redirect: {burst: 5}", ErrUnknownOverride, "production.rules.redirect"},
		{"zero value in production", "create: {burst: 3, rate: 10}", "create: {burst: 0}", ErrNotPositive, "production"},
		{"production burst above rate x 10", "create: {burst: 3, rate: 10}", "create: {burst: 11, rate: 1}", ErrBurstTooHigh, "production"},
		{"production per out of range", "create: {burst: 3, rate: 10}", "create: {per: 48h}", ErrPerRange, "production"},
		{"production limit on a token bucket", "create: {burst: 3, rate: 10}", "create: {limit: 3}", ErrWrongField, "production"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := edit(t, tt.old, tt.new)
			_, err := parseRules([]byte(data), EnvLocal)
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
			if !strings.Contains(err.Error(), tt.wantMention) {
				t.Errorf("error %q does not mention %q", err, tt.wantMention)
			}
		})
	}
}

func TestParseRejectsWholeFile(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want error
	}{
		{"empty file", "", ErrBadYAML},
		{"only comments", "# nothing here\n", ErrBadYAML},
		{"no defaults section", "production:\n  rules:\n    create: {burst: 3}\n", ErrNoDefaultRule},
		{"a list instead of a mapping", "- defaults\n", ErrBadYAML},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseRules([]byte(tt.yaml), EnvLocal)
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestParseAcceptsBoundaryValues(t *testing.T) {
	tests := []struct {
		name     string
		old, new string
	}{
		{"per of exactly 1s", "per: 15m", "per: 1s"},
		{"per of exactly 24h", "per: 1h", "per: 24h"},
		{"burst of exactly rate x 10", "burst: 60, rate: 300", "burst: 3000, rate: 300"},
		{"sliding log limit of exactly 1000", "limit: 5", "limit: 1000"},
		{"redis timeout of exactly 500ms", "redis_timeout: 50ms", "redis_timeout: 500ms"},
		{"no trusted hops", "trust_proxy_hops: 1", "trust_proxy_hops: 0"},
		{"header cap of exactly 64KB", "max_header_bytes: 8192", "max_header_bytes: 65536"},
		{"upstream wait just under the write timeout", "response_header_timeout: 8s", "response_header_timeout: 9999ms"},
		{"empty override", "create: {burst: 3, rate: 10}", "create: {}"},
		{"no production section", "production:\n  rules:\n    create: {burst: 3, rate: 10}\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := edit(t, tt.old, tt.new)
			for _, env := range []string{EnvLocal, EnvProduction} {
				if _, err := parseRules([]byte(data), env); err != nil {
					t.Errorf("%s: %v", env, err)
				}
			}
		})
	}
}

func TestParseReportsEveryProblem(t *testing.T) {
	data := strings.Replace(validRules, "redis_timeout: 50ms", "redis_timeout: 2s", 1)
	data = strings.Replace(data, "fail: closed", "fail: maybe", 1)
	data = strings.Replace(data, "burst: 60, rate: 300", "burst: 0, rate: 300", 1)

	_, err := parseRules([]byte(data), EnvLocal)
	for _, want := range []error{ErrRedisTimeout, ErrBadFailMode, ErrNotPositive} {
		if !errors.Is(err, want) {
			t.Errorf("error %v does not include %v", err, want)
		}
	}
}

func TestOverridesDoNotChangeDefaults(t *testing.T) {
	var f rulesFile
	if err := decodeStrict([]byte(validRules), &f); err != nil {
		t.Fatal(err)
	}
	if _, err := applyOverrides(f.Defaults, f.Production.Rules); err != nil {
		t.Fatal(err)
	}
	if got := f.Defaults.Rules["create"].Burst; got != 10 {
		t.Errorf("defaults create burst = %d after applying overrides, want 10", got)
	}
}

// The shipped file must hold exactly the values in SPEC section 7.
func TestShippedRulesMatchSpec(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "rules.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	tb := func(burst, rate int, per time.Duration) Rule {
		return Rule{Algorithm: AlgTokenBucket, Burst: burst, Rate: rate, Per: per, Fail: FailOpen}
	}
	login := Rule{Algorithm: AlgSlidingLog, Limit: 5, Per: 15 * time.Minute, Fail: FailClosed}
	want := map[string]map[string]Rule{
		EnvLocal: {
			"admin_login": login,
			"admin":       tb(20, 60, time.Minute),
			"create":      tb(10, 60, time.Hour),
			"manage":      tb(10, 60, time.Minute),
			"redirect":    tb(120, 600, time.Minute),
			"default":     tb(60, 300, time.Minute),
		},
		EnvProduction: {
			"admin_login": login,
			"admin":       tb(10, 30, time.Minute),
			"create":      tb(3, 10, time.Hour),
			"manage":      tb(5, 20, time.Minute),
			"redirect":    tb(60, 120, time.Minute),
			"default":     tb(30, 120, time.Minute),
		},
	}

	for env, wantRules := range want {
		t.Run(env, func(t *testing.T) {
			s, err := parseRules(data, env)
			if err != nil {
				t.Fatalf("parseRules: %v", err)
			}
			compareRules(t, s.Rules, wantRules)
			if s.RedisTimeout != 50*time.Millisecond || s.TrustProxyHops != 1 || s.MaxBodyBytes != 16384 {
				t.Errorf("redis_timeout %v, trust_proxy_hops %d, max_body_bytes %d; want 50ms, 1, 16384",
					s.RedisTimeout, s.TrustProxyHops, s.MaxBodyBytes)
			}
			if s.Server.ShutdownTimeout != 10*time.Second || s.Server.MaxHeaderBytes != 8192 {
				t.Errorf("shutdown_timeout %v, max_header_bytes %d; want 10s, 8192", s.Server.ShutdownTimeout, s.Server.MaxHeaderBytes)
			}
			if s.Upstream.DialTimeout != 2*time.Second || s.Upstream.ResponseHeaderTimeout != 8*time.Second {
				t.Errorf("upstream = %+v, want dial 2s and response header 8s", s.Upstream)
			}
		})
	}
}

func TestDemoRulesAreTenPerMinute(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "rules.demo.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := parseRules(data, EnvLocal)
	if err != nil {
		t.Fatalf("parseRules: %v", err)
	}
	if len(s.Rules) != len(knownRules) {
		t.Errorf("demo file has %d rules, want all %d", len(s.Rules), len(knownRules))
	}
	for name, r := range s.Rules {
		if r.Per != time.Minute {
			t.Errorf("%s: per = %v, want 1m", name, r.Per)
		}
		switch r.Algorithm {
		case AlgTokenBucket:
			if r.Burst != 10 || r.Rate != 10 {
				t.Errorf("%s: burst %d rate %d, want 10 and 10", name, r.Burst, r.Rate)
			}
		default:
			if r.Limit != 10 {
				t.Errorf("%s: limit = %d, want 10", name, r.Limit)
			}
		}
	}
	if s.Rules["admin_login"].Fail != FailClosed {
		t.Error("admin_login must fail closed in the demo file too")
	}
}

func compareRules(t *testing.T, got, want map[string]Rule) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("got %d rules, want %d", len(got), len(want))
	}
	for name, w := range want {
		g, ok := got[name]
		if !ok {
			t.Errorf("rule %s missing", name)
			continue
		}
		if g != w {
			t.Errorf("rule %s = %+v, want %+v", name, g, w)
		}
	}
}

func TestKnownRulesReturnsACopy(t *testing.T) {
	got := KnownRules()
	if !slices.Equal(got, knownRules) {
		t.Fatalf("KnownRules() = %v, want %v", got, knownRules)
	}
	got[0] = "changed"
	if knownRules[0] == "changed" {
		t.Error("changing the returned slice changed the accepted rule names")
	}
}
