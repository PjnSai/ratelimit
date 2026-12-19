package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/PjnSai/ratelimit/limiter"
)

const (
	AlgFixedWindow = "fixed_window"
	AlgSlidingLog  = "sliding_log"
	AlgTokenBucket = "token_bucket"

	FailOpen   = "open"
	FailClosed = "closed"

	RuleAdminLogin = "admin_login"
	RuleAdmin      = "admin"
	RuleCreate     = "create"
	RuleManage     = "manage"
	RuleRedirect   = "redirect"
	RuleDefault    = "default"
)

// Bounds every rules file has to stay inside. They're safety rails rather
// than tunable limits, so they live here and not in the rules file.
const (
	minPer             = time.Second
	maxPer             = 24 * time.Hour
	maxBurstFactor     = 10
	maxSlidingLogLimit = limiter.MaxLogLimit
	maxRedisTimeout    = 500 * time.Millisecond
	maxHeaderBytes     = 64 << 10
)

// knownRules are the rule names the proxy matches routes to. Any other name
// is rejected, so a misspelt rule can't leave its route on the default.
var knownRules = []string{RuleAdminLogin, RuleAdmin, RuleCreate, RuleManage, RuleRedirect, RuleDefault}

// KnownRules returns a copy, so callers can't change which names are accepted.
func KnownRules() []string {
	return slices.Clone(knownRules)
}

var (
	ErrBadYAML          = errors.New("invalid rules file")
	ErrUnknownRule      = errors.New("unknown rule name")
	ErrNoDefaultRule    = errors.New(`the "default" rule is required`)
	ErrNoFailMode       = errors.New(`fail must be set to "open" or "closed"`)
	ErrBadFailMode      = errors.New(`fail must be "open" or "closed"`)
	ErrUnknownAlgorithm = errors.New("algorithm must be fixed_window, sliding_log or token_bucket")
	ErrWrongField       = errors.New("not used by this algorithm")
	ErrNotPositive      = errors.New("must be greater than zero")
	ErrPerRange         = errors.New("per must be between 1s and 24h")
	ErrBurstTooHigh     = errors.New("burst must not be more than rate x 10")
	ErrLogLimitTooHigh  = fmt.Errorf("sliding_log limit must not be more than %d", maxSlidingLogLimit)
	ErrUnknownOverride  = errors.New("production override for a rule that isn't in defaults")
	ErrRedisTimeout     = errors.New("redis_timeout must not be more than 500ms")
	ErrTrustProxyHops   = errors.New("trust_proxy_hops must be 0 or 1")
	ErrHeadersTooBig    = fmt.Errorf("max_header_bytes must not be more than %d", maxHeaderBytes)
	ErrUpstreamTimeout  = errors.New("response_header_timeout must be shorter than server.write_timeout")
)

type Settings struct {
	RedisTimeout   time.Duration   `yaml:"redis_timeout"`
	TrustProxyHops int             `yaml:"trust_proxy_hops"`
	MaxBodyBytes   int64           `yaml:"max_body_bytes"`
	Server         Server          `yaml:"server"`
	Upstream       Upstream        `yaml:"upstream"`
	Rules          map[string]Rule `yaml:"rules"`
}

type Server struct {
	ReadHeaderTimeout time.Duration `yaml:"read_header_timeout"`
	ReadTimeout       time.Duration `yaml:"read_timeout"`
	WriteTimeout      time.Duration `yaml:"write_timeout"`
	IdleTimeout       time.Duration `yaml:"idle_timeout"`
	ShutdownTimeout   time.Duration `yaml:"shutdown_timeout"`
	MaxHeaderBytes    int           `yaml:"max_header_bytes"`
}

// Upstream bounds how long shortlink gets. The response header timeout has to
// be shorter than the server's write timeout, so a slow shortlink gets a 504
// instead of a dropped connection.
type Upstream struct {
	DialTimeout           time.Duration `yaml:"dial_timeout"`
	ResponseHeaderTimeout time.Duration `yaml:"response_header_timeout"`
}

// Rule is one limit. Token bucket uses Burst, Rate and Per (Rate tokens are
// added every Per, up to Burst). Fixed window and sliding log use Limit and Per.
type Rule struct {
	Algorithm string        `yaml:"algorithm"`
	Limit     int           `yaml:"limit"`
	Burst     int           `yaml:"burst"`
	Rate      int           `yaml:"rate"`
	Per       time.Duration `yaml:"per"`
	Fail      string        `yaml:"fail"`
}

// ruleOverride can only change numbers. Switching a rule's algorithm or fail
// mode between environments would make local testing misleading.
type ruleOverride struct {
	Limit *int           `yaml:"limit"`
	Burst *int           `yaml:"burst"`
	Rate  *int           `yaml:"rate"`
	Per   *time.Duration `yaml:"per"`
}

type rulesFile struct {
	Defaults   Settings `yaml:"defaults"`
	Production struct {
		Rules map[string]ruleOverride `yaml:"rules"`
	} `yaml:"production"`
}

// parseRules checks both environments every time, so a bad production value
// fails on a developer's machine and in CI, not on deploy.
func parseRules(data []byte, env string) (Settings, error) {
	var f rulesFile
	if err := decodeStrict(data, &f); err != nil {
		return Settings{}, fmt.Errorf("%w: %w", ErrBadYAML, err)
	}
	if err := f.Defaults.validate(); err != nil {
		return Settings{}, err
	}
	prod, err := applyOverrides(f.Defaults, f.Production.Rules)
	if err != nil {
		return Settings{}, err
	}
	if err := prod.validate(); err != nil {
		return Settings{}, fmt.Errorf("with production overrides: %w", err)
	}
	if env == EnvProduction {
		return prod, nil
	}
	return f.Defaults, nil
}

func applyOverrides(base Settings, overrides map[string]ruleOverride) (Settings, error) {
	out := base
	out.Rules = maps.Clone(base.Rules)

	var errs []error
	for _, name := range slices.Sorted(maps.Keys(overrides)) {
		r, ok := out.Rules[name]
		if !ok {
			errs = append(errs, fmt.Errorf("production.rules.%s: %w", name, ErrUnknownOverride))
			continue
		}
		o := overrides[name]
		if o.Limit != nil {
			r.Limit = *o.Limit
		}
		if o.Burst != nil {
			r.Burst = *o.Burst
		}
		if o.Rate != nil {
			r.Rate = *o.Rate
		}
		if o.Per != nil {
			r.Per = *o.Per
		}
		out.Rules[name] = r
	}
	return out, errors.Join(errs...)
}

// validate reports every problem at once, so fixing a file takes one pass.
func (s Settings) validate() error {
	var errs []error
	add := func(field string, err error) {
		errs = append(errs, fmt.Errorf("%s: %w", field, err))
	}

	switch {
	case s.RedisTimeout <= 0:
		add("redis_timeout", ErrNotPositive)
	case s.RedisTimeout > maxRedisTimeout:
		add("redis_timeout", ErrRedisTimeout)
	}
	if s.TrustProxyHops != 0 && s.TrustProxyHops != 1 {
		add("trust_proxy_hops", ErrTrustProxyHops)
	}
	if s.MaxBodyBytes <= 0 {
		add("max_body_bytes", ErrNotPositive)
	}
	switch {
	case s.Server.MaxHeaderBytes <= 0:
		add("server.max_header_bytes", ErrNotPositive)
	case s.Server.MaxHeaderBytes > maxHeaderBytes:
		add("server.max_header_bytes", ErrHeadersTooBig)
	}

	timeouts := []struct {
		name string
		d    time.Duration
	}{
		{"server.read_header_timeout", s.Server.ReadHeaderTimeout},
		{"server.read_timeout", s.Server.ReadTimeout},
		{"server.write_timeout", s.Server.WriteTimeout},
		{"server.idle_timeout", s.Server.IdleTimeout},
		{"server.shutdown_timeout", s.Server.ShutdownTimeout},
		{"upstream.dial_timeout", s.Upstream.DialTimeout},
		{"upstream.response_header_timeout", s.Upstream.ResponseHeaderTimeout},
	}
	for _, t := range timeouts {
		if t.d <= 0 {
			add(t.name, ErrNotPositive)
		}
	}
	if s.Upstream.ResponseHeaderTimeout > 0 && s.Upstream.ResponseHeaderTimeout >= s.Server.WriteTimeout {
		add("upstream.response_header_timeout", ErrUpstreamTimeout)
	}

	if _, ok := s.Rules[RuleDefault]; !ok {
		errs = append(errs, ErrNoDefaultRule)
	}
	for _, name := range slices.Sorted(maps.Keys(s.Rules)) {
		if !slices.Contains(knownRules, name) {
			add("rules."+name, ErrUnknownRule)
			continue
		}
		for _, err := range s.Rules[name].validate() {
			add("rules."+name, err)
		}
	}
	return errors.Join(errs...)
}

func (r Rule) validate() []error {
	var errs []error
	field := func(name string, err error) {
		errs = append(errs, fmt.Errorf("%s: %w", name, err))
	}

	switch r.Fail {
	case FailOpen, FailClosed:
	case "":
		errs = append(errs, ErrNoFailMode)
	default:
		errs = append(errs, fmt.Errorf("%w, got %q", ErrBadFailMode, r.Fail))
	}

	if r.Per < minPer || r.Per > maxPer {
		errs = append(errs, fmt.Errorf("%w, got %s", ErrPerRange, r.Per))
	}

	switch r.Algorithm {
	case AlgTokenBucket:
		if r.Limit != 0 {
			field("limit", ErrWrongField)
		}
		if r.Burst <= 0 {
			field("burst", ErrNotPositive)
		}
		if r.Rate <= 0 {
			field("rate", ErrNotPositive)
		}
		// Same as burst > rate*10, written so a huge rate can't overflow.
		if r.Burst > 0 && r.Rate > 0 && (r.Burst-1)/maxBurstFactor >= r.Rate {
			errs = append(errs, ErrBurstTooHigh)
		}
	case AlgFixedWindow, AlgSlidingLog:
		if r.Burst != 0 {
			field("burst", ErrWrongField)
		}
		if r.Rate != 0 {
			field("rate", ErrWrongField)
		}
		if r.Limit <= 0 {
			field("limit", ErrNotPositive)
		}
		if r.Algorithm == AlgSlidingLog && r.Limit > maxSlidingLogLimit {
			errs = append(errs, ErrLogLimitTooHigh)
		}
	default:
		errs = append(errs, fmt.Errorf("%w, got %q", ErrUnknownAlgorithm, r.Algorithm))
	}
	return errs
}

// decodeStrict rejects unknown keys, duplicate keys and extra documents, so a
// typo stops startup instead of switching a limit off.
func decodeStrict(data []byte, out any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("file is empty")
		}
		return err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("file must hold exactly one YAML document")
	}
	return nil
}
