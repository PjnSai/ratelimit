package proxy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/PjnSai/ratelimit/internal/config"
)

// Key is the Redis key for one client under one rule (SPEC 6.1).
func Key(rule, id string) string {
	return "rl:" + rule + ":" + id
}

// State is what Redis holds for one client under one rule.
type State struct {
	Rule      string
	Algorithm string
	// Counted is false when nothing is counted for the client right now, so
	// it has the rule's full allowance.
	Counted    bool
	Used       int     // fixed window and sliding log
	Tokens     float64 // token bucket
	Remaining  int
	Blocked    bool
	RetryAfter time.Duration // zero unless blocked
	// Reset is when the window ends (fixed window), the oldest entry leaves
	// the window (sliding log) or the bucket is full again (token bucket).
	// Zero when there's nothing to wait for.
	Reset time.Time
	Now   time.Time // Redis TIME
}

// Inspect reads a client's state with read-only commands sent in one MULTI,
// so the snapshot is consistent and no script runs: looking never spends a
// token or adds a log entry (SPEC 6.8). The sums follow the Lua scripts in
// package limiter.
func Inspect(ctx context.Context, rdb redis.Cmdable, rule string, r config.Rule, key string) (State, error) {
	st := State{Rule: rule, Algorithm: r.Algorithm}
	var err error
	switch r.Algorithm {
	case config.AlgFixedWindow:
		err = inspectFixedWindow(ctx, rdb, r, key, &st)
	case config.AlgSlidingLog:
		err = inspectSlidingLog(ctx, rdb, r, key, &st)
	case config.AlgTokenBucket:
		err = inspectTokenBucket(ctx, rdb, r, key, &st)
	default:
		return State{}, fmt.Errorf("unknown algorithm %q", r.Algorithm)
	}
	if err != nil {
		return State{}, fmt.Errorf("reading Redis: %w", err)
	}
	return st, nil
}

// firstErr returns the first real error. A missing key (redis.Nil) is a
// normal answer here, not a failure.
func firstErr(cmds ...redis.Cmder) error {
	for _, c := range cmds {
		if err := c.Err(); err != nil && !errors.Is(err, redis.Nil) {
			return err
		}
	}
	return nil
}

func inspectFixedWindow(ctx context.Context, rdb redis.Cmdable, r config.Rule, key string, st *State) error {
	var now *redis.TimeCmd
	var count *redis.StringCmd
	var expires *redis.Cmd
	_, _ = rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		now = p.Time(ctx)
		count = p.Get(ctx, key)
		expires = p.Do(ctx, "PEXPIRETIME", key)
		return nil
	})
	if err := firstErr(now, count, expires); err != nil {
		return err
	}
	st.Now = now.Val()
	nowUS := st.Now.UnixMicro()
	windowUS := r.Per.Microseconds()
	resetMS := (nowUS - nowUS%windowUS + windowUS) / 1000

	// A key whose expiry is before this window's end belongs to the last
	// window, so its count no longer applies (as in fixed_window.lua).
	exp, err := expires.Int64()
	if err != nil {
		return err
	}
	if exp >= resetMS {
		used, err := strconv.Atoi(count.Val())
		if err != nil {
			return fmt.Errorf("fixed window count: %w", err)
		}
		st.Counted, st.Used, resetMS = true, used, exp
	}
	st.Remaining = max(0, r.Limit-st.Used)
	st.Reset = time.UnixMilli(resetMS).UTC()
	if st.Used >= r.Limit {
		st.Blocked = true
		st.RetryAfter = time.Duration(resetMS*1000-nowUS) * time.Microsecond
	}
	return nil
}

func inspectSlidingLog(ctx context.Context, rdb redis.Cmdable, r config.Rule, key string, st *State) error {
	// Entries at or before now minus the window are the ones the script
	// would trim, so only later ones count. TIME's value isn't known until
	// the reply, so the whole log is read (the script keeps it to at most the
	// rule's limit, itself capped at limiter.MaxLogLimit) and filtered here.
	var now *redis.TimeCmd
	var all *redis.ZSliceCmd
	_, _ = rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		now = p.Time(ctx)
		all = p.ZRangeWithScores(ctx, key, 0, -1)
		return nil
	})
	if err := firstErr(now, all); err != nil {
		return err
	}
	st.Now = now.Val()
	nowUS := float64(st.Now.UnixMicro())
	windowUS := float64(r.Per.Microseconds())

	oldest := math.Inf(1)
	for _, z := range all.Val() {
		if z.Score > nowUS-windowUS {
			st.Used++
			oldest = min(oldest, z.Score)
		}
	}
	st.Counted = st.Used > 0
	st.Remaining = max(0, r.Limit-st.Used)
	if !st.Counted {
		return nil
	}
	reset := oldest + windowUS
	st.Reset = time.UnixMicro(int64(reset)).UTC()
	if st.Used >= r.Limit {
		st.Blocked = true
		st.RetryAfter = time.Duration(reset-nowUS) * time.Microsecond
	}
	return nil
}

func inspectTokenBucket(ctx context.Context, rdb redis.Cmdable, r config.Rule, key string, st *State) error {
	var now *redis.TimeCmd
	var fields *redis.SliceCmd
	_, _ = rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		now = p.Time(ctx)
		fields = p.HMGet(ctx, key, "tokens", "ts")
		return nil
	})
	if err := firstErr(now, fields); err != nil {
		return err
	}
	st.Now = now.Val()
	nowUS := float64(st.Now.UnixMicro())
	usPerToken := float64(r.Per.Microseconds()) / float64(r.Rate)
	burst := float64(r.Burst)

	st.Tokens = burst
	vals := fields.Val()
	if len(vals) == 2 && vals[0] != nil && vals[1] != nil {
		tokens, err1 := strconv.ParseFloat(fmt.Sprint(vals[0]), 64)
		ts, err2 := strconv.ParseFloat(fmt.Sprint(vals[1]), 64)
		if err := errors.Join(err1, err2); err != nil {
			return fmt.Errorf("token bucket fields: %w", err)
		}
		st.Tokens = min(burst, tokens+max(0, nowUS-ts)/usPerToken)
	}
	// Same rounding as token_bucket.lua.
	st.Tokens = math.Floor(st.Tokens*1e6+0.5) / 1e6
	st.Counted = st.Tokens < burst
	st.Remaining = int(math.Floor(st.Tokens))
	if st.Counted {
		st.Reset = time.UnixMicro(int64(nowUS + (burst-st.Tokens)*usPerToken)).UTC()
	}
	if st.Tokens < 1 {
		st.Blocked = true
		st.RetryAfter = time.Duration((1-st.Tokens)*usPerToken) * time.Microsecond
	}
	return nil
}
