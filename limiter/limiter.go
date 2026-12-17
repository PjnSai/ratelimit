// Package limiter counts requests in Redis with one of three algorithms:
// fixed window, sliding log or token bucket.
//
// Each check is a single Lua script that reads Redis TIME, touches one key and
// sets that key's expiry, so it is atomic across every process sharing the
// Redis server and never depends on the caller's clock.
package limiter

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Decision is the result of one check.
type Decision struct {
	Allowed    bool
	Limit      int
	Remaining  int
	RetryAfter time.Duration // zero when allowed
	Reset      time.Time     // from Redis TIME
}

// Limiter checks and counts one request for key.
type Limiter interface {
	Allow(ctx context.Context, key string) (Decision, error)
}

const (
	// MaxLogLimit caps a sliding log, which stores one entry per allowed request.
	MaxLogLimit = 1000
	// MaxKeyLength bounds the memory one key name can take in Redis. Keys
	// built as rl:<rule>:<32 hex chars> are well under it.
	MaxKeyLength = 128
)

var (
	ErrNoClient   = errors.New("limiter: Redis client is nil")
	ErrBadCount   = errors.New("limiter: limit, burst and rate must be greater than zero")
	ErrBadPeriod  = errors.New("limiter: period must be a whole number of milliseconds, at least 1ms")
	ErrLogTooLong = fmt.Errorf("limiter: sliding log limit must not be more than %d", MaxLogLimit)
	ErrEmptyKey   = errors.New("limiter: key is empty")
	ErrKeyTooLong = fmt.Errorf("limiter: key is longer than %d bytes", MaxKeyLength)
	errBadReply   = errors.New("limiter: unexpected reply from script")
)

var (
	//go:embed fixed_window.lua
	fixedWindowLua string
	//go:embed sliding_log.lua
	slidingLogLua string
	//go:embed token_bucket.lua
	tokenBucketLua string

	// Run sends EVALSHA and falls back to EVAL on NOSCRIPT, which also puts
	// the script back in Redis's cache after a restart or SCRIPT FLUSH.
	fixedWindowScript = redis.NewScript(fixedWindowLua)
	slidingLogScript  = redis.NewScript(slidingLogLua)
	tokenBucketScript = redis.NewScript(tokenBucketLua)
)

// FixedWindow allows limit requests per window, with windows aligned to Redis
// time. A client can get up to twice the limit through around a boundary.
type FixedWindow struct {
	rdb    redis.Scripter
	limit  int
	window time.Duration
}

func NewFixedWindow(rdb redis.Scripter, limit int, window time.Duration) (*FixedWindow, error) {
	if err := check(rdb, window, limit); err != nil {
		return nil, err
	}
	return &FixedWindow{rdb: rdb, limit: limit, window: window}, nil
}

func (l *FixedWindow) Allow(ctx context.Context, key string) (Decision, error) {
	return run(ctx, l.rdb, fixedWindowScript, key, l.limit, l.limit, l.window.Milliseconds())
}

// SlidingLog allows limit requests in any rolling window. It's exact but
// stores one entry per allowed request, so the limit is capped at MaxLogLimit.
type SlidingLog struct {
	rdb    redis.Scripter
	limit  int
	window time.Duration
}

func NewSlidingLog(rdb redis.Scripter, limit int, window time.Duration) (*SlidingLog, error) {
	if err := check(rdb, window, limit); err != nil {
		return nil, err
	}
	if limit > MaxLogLimit {
		return nil, ErrLogTooLong
	}
	return &SlidingLog{rdb: rdb, limit: limit, window: window}, nil
}

func (l *SlidingLog) Allow(ctx context.Context, key string) (Decision, error) {
	var b [8]byte
	_, _ = rand.Read(b[:]) // never fails since Go 1.24
	return run(ctx, l.rdb, slidingLogScript, key, l.limit, l.limit, l.window.Milliseconds(), hex.EncodeToString(b[:]))
}

// TokenBucket allows bursts of up to burst requests, refilled at rate tokens
// per period.
type TokenBucket struct {
	rdb    redis.Scripter
	burst  int
	rate   int
	period time.Duration
}

func NewTokenBucket(rdb redis.Scripter, burst, rate int, period time.Duration) (*TokenBucket, error) {
	if err := check(rdb, period, burst, rate); err != nil {
		return nil, err
	}
	return &TokenBucket{rdb: rdb, burst: burst, rate: rate, period: period}, nil
}

func (l *TokenBucket) Allow(ctx context.Context, key string) (Decision, error) {
	return run(ctx, l.rdb, tokenBucketScript, key, l.burst, l.burst, l.rate, l.period.Milliseconds())
}

// check keeps values the scripts can't handle out of Redis. The tighter bounds
// for the rules file live in internal/config.
func check(rdb redis.Scripter, period time.Duration, counts ...int) error {
	if isNil(rdb) {
		return ErrNoClient
	}
	for _, n := range counts {
		if n <= 0 {
			return ErrBadCount
		}
	}
	if period < time.Millisecond || period%time.Millisecond != 0 {
		return ErrBadPeriod
	}
	return nil
}

// isNil also catches a nil *redis.Client (or cluster or ring client) inside
// the interface, which a plain == nil check misses.
func isNil(rdb redis.Scripter) bool {
	switch c := rdb.(type) {
	case nil:
		return true
	case *redis.Client:
		return c == nil
	case *redis.ClusterClient:
		return c == nil
	case *redis.Ring:
		return c == nil
	}
	return false
}

func run(ctx context.Context, rdb redis.Scripter, s *redis.Script, key string, limit int, args ...any) (Decision, error) {
	if key == "" {
		return Decision{}, ErrEmptyKey
	}
	if len(key) > MaxKeyLength {
		return Decision{}, ErrKeyTooLong
	}
	res, err := s.Run(ctx, rdb, []string{key}, args...).Int64Slice()
	if err != nil {
		return Decision{}, fmt.Errorf("limiter: %w", err)
	}
	if len(res) != 4 {
		return Decision{}, fmt.Errorf("%w: %v", errBadReply, res)
	}
	return Decision{
		Allowed:    res[0] == 1,
		Limit:      limit,
		Remaining:  int(res[1]),
		RetryAfter: time.Duration(res[2]) * time.Millisecond,
		Reset:      time.UnixMilli(res[3]),
	}, nil
}
