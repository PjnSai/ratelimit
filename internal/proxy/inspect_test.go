package proxy

import (
	"context"
	"crypto/rand"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/PjnSai/ratelimit/internal/config"
	"github.com/PjnSai/ratelimit/limiter"
)

// inspectRules use an hour so nothing refills or rolls over mid-test.
var inspectRules = map[string]config.Rule{
	config.AlgTokenBucket: {Algorithm: config.AlgTokenBucket, Burst: 3, Rate: 1, Per: time.Hour},
	config.AlgFixedWindow: {Algorithm: config.AlgFixedWindow, Limit: 3, Per: time.Hour},
	config.AlgSlidingLog:  {Algorithm: config.AlgSlidingLog, Limit: 3, Per: time.Hour},
}

func testKey() string {
	return Key("inspect", rand.Text())
}

func limiterFor(t *testing.T, r config.Rule) limiter.Limiter {
	t.Helper()
	l, err := newLimiter(rdb, r)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func allow(t *testing.T, l limiter.Limiter, key string) limiter.Decision {
	t.Helper()
	d, err := l.Allow(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func inspectKey(t *testing.T, r config.Rule, key string) State {
	t.Helper()
	st, err := Inspect(context.Background(), rdb, "inspect", r, key)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func near(a, b time.Time, within time.Duration) bool {
	d := a.Sub(b)
	return d >= -within && d <= within
}

func TestKey(t *testing.T) {
	if got := Key("create", "0123abcd"); got != "rl:create:0123abcd" {
		t.Errorf("Key = %q", got)
	}
}

func TestInspectNewClientHasFullAllowance(t *testing.T) {
	needRedis(t)
	for alg, r := range inspectRules {
		t.Run(alg, func(t *testing.T) {
			st := inspectKey(t, r, testKey())
			if st.Counted || st.Blocked || st.Remaining != 3 || st.Used != 0 || !st.Reset.IsZero() && alg != config.AlgFixedWindow {
				t.Errorf("new client: %+v", st)
			}
			if st.Now.IsZero() || st.Rule != "inspect" || st.Algorithm != alg {
				t.Errorf("rule, algorithm or Redis time missing: %+v", st)
			}
		})
	}
}

func TestInspectMatchesTheLimiter(t *testing.T) {
	needRedis(t)
	for alg, r := range inspectRules {
		t.Run(alg, func(t *testing.T) {
			key, l := testKey(), limiterFor(t, r)
			allow(t, l, key)
			d := allow(t, l, key)
			st := inspectKey(t, r, key)
			if !st.Counted || st.Blocked || st.Remaining != d.Remaining {
				t.Errorf("after two requests: %+v, limiter said %d remaining", st, d.Remaining)
			}
			if !near(st.Reset, d.Reset, time.Second) {
				t.Errorf("Reset = %v, limiter said %v", st.Reset, d.Reset)
			}

			allow(t, l, key)
			d = allow(t, l, key)
			if d.Allowed {
				t.Fatal("fourth request allowed")
			}
			st = inspectKey(t, r, key)
			if !st.Blocked || st.Remaining != 0 {
				t.Errorf("after running out: %+v", st)
			}
			if diff := st.RetryAfter - d.RetryAfter; diff < -time.Second || diff > time.Second {
				t.Errorf("RetryAfter = %v, limiter said %v", st.RetryAfter, d.RetryAfter)
			}
		})
	}
}

// writeCommands are the commands the limiter's scripts and any careless
// read could use to change a key.
var writeCommands = []string{
	"set", "getset", "getdel", "getex", "incr", "incrby", "hset", "hmset", "hdel", "hincrbyfloat",
	"zadd", "zrem", "zremrangebyscore", "zremrangebyrank", "zpopmin",
	"expire", "pexpire", "expireat", "pexpireat", "persist", "del", "unlink",
	"eval", "evalsha", "eval_ro", "evalsha_ro", "fcall", "fcall_ro", "script|load",
}

func commandCalls(t *testing.T) map[string]int {
	t.Helper()
	info, err := rdb.Info(context.Background(), "commandstats").Result()
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	for line := range strings.Lines(info) {
		name, rest, ok := strings.Cut(strings.TrimSpace(line), ":calls=")
		if !ok {
			continue
		}
		n, _, _ := strings.Cut(rest, ",")
		calls[strings.TrimPrefix(name, "cmdstat_")], _ = strconv.Atoi(n)
	}
	return calls
}

func TestInspectChangesNothing(t *testing.T) {
	needRedis(t)
	ctx := context.Background()
	for alg, r := range inspectRules {
		t.Run(alg, func(t *testing.T) {
			key, l := testKey(), limiterFor(t, r)
			allow(t, l, key)
			allow(t, l, key)
			before, err := rdb.Dump(ctx, key).Result()
			if err != nil {
				t.Fatal(err)
			}
			expiry, err := rdb.Do(ctx, "PEXPIRETIME", key).Int64()
			if err != nil {
				t.Fatal(err)
			}
			calls := commandCalls(t)

			for range 5 {
				inspectKey(t, r, key)
			}

			after := commandCalls(t)
			for _, c := range writeCommands {
				if after[c] != calls[c] {
					t.Errorf("%s called %d times during inspect", c, after[c]-calls[c])
				}
			}
			if got, _ := rdb.Dump(ctx, key).Result(); got != before {
				t.Error("key's value changed")
			}
			if got, _ := rdb.Do(ctx, "PEXPIRETIME", key).Int64(); got != expiry {
				t.Errorf("expiry moved from %d to %d", expiry, got)
			}
			// The limiter still sees the third request as the third.
			if d := allow(t, l, key); !d.Allowed || d.Remaining != 0 {
				t.Errorf("next request after inspect: %+v", d)
			}
		})
	}
}

func redisNow(t *testing.T) time.Time {
	t.Helper()
	now, err := rdb.Time(context.Background()).Result()
	if err != nil {
		t.Fatal(err)
	}
	return now
}

func TestInspectTokenBucketRefills(t *testing.T) {
	needRedis(t)
	r := inspectRules[config.AlgTokenBucket]
	key := testKey()
	// Empty half an hour ago, one token an hour: half a token back by now.
	ts := redisNow(t).Add(-30 * time.Minute).UnixMicro()
	if err := rdb.HSet(context.Background(), key, "tokens", 0, "ts", ts).Err(); err != nil {
		t.Fatal(err)
	}
	rdb.Expire(context.Background(), key, time.Hour)

	st := inspectKey(t, r, key)
	if st.Tokens < 0.49 || st.Tokens > 0.51 || !st.Blocked || st.Remaining != 0 {
		t.Fatalf("half refilled: %+v", st)
	}
	if st.RetryAfter < 29*time.Minute || st.RetryAfter > 31*time.Minute {
		t.Errorf("RetryAfter = %v, want about 30m", st.RetryAfter)
	}
	if !near(st.Reset, st.Now.Add(150*time.Minute), time.Minute) {
		t.Errorf("full again at %v, want about 2h30m after %v", st.Reset, st.Now)
	}
}

func TestInspectTokenBucketNeverOverBurst(t *testing.T) {
	needRedis(t)
	r := inspectRules[config.AlgTokenBucket]
	key := testKey()
	ts := redisNow(t).Add(-10 * time.Hour).UnixMicro()
	rdb.HSet(context.Background(), key, "tokens", 1, "ts", ts)
	rdb.Expire(context.Background(), key, time.Hour)
	if st := inspectKey(t, r, key); st.Tokens != 3 || st.Counted {
		t.Errorf("long idle bucket: %+v, want full at 3", st)
	}
}

func TestInspectSlidingLogIgnoresOldEntries(t *testing.T) {
	needRedis(t)
	r := inspectRules[config.AlgSlidingLog]
	key := testKey()
	now := redisNow(t)
	ctx := context.Background()
	for i, age := range []time.Duration{2 * time.Hour, 61 * time.Minute, 10 * time.Minute, time.Minute} {
		score := float64(now.Add(-age).UnixMicro())
		rdb.ZAdd(ctx, key, redis.Z{Score: score, Member: strconv.Itoa(i)})
	}
	rdb.Expire(ctx, key, time.Hour)

	st := inspectKey(t, r, key)
	if st.Used != 2 || st.Remaining != 1 || st.Blocked {
		t.Fatalf("two of four entries in the window: %+v", st)
	}
	if !near(st.Reset, now.Add(50*time.Minute), time.Minute) {
		t.Errorf("next slot at %v, want about 50m after %v", st.Reset, now)
	}
}

func TestInspectFixedWindowEndsOnTheHour(t *testing.T) {
	needRedis(t)
	r := inspectRules[config.AlgFixedWindow]
	st := inspectKey(t, r, testKey())
	want := st.Now.Truncate(time.Hour).Add(time.Hour)
	if !st.Reset.Equal(want) {
		t.Errorf("window ends %v, want %v", st.Reset, want)
	}
}

func TestInspectFixedWindowIgnoresAnEarlierWindow(t *testing.T) {
	needRedis(t)
	r := inspectRules[config.AlgFixedWindow]
	key := testKey()
	ctx := context.Background()
	now := redisNow(t)
	end := now.Truncate(time.Hour).Add(time.Hour)
	// Expiring before this window ends, like a key left by a shorter window
	// before the rule changed. The script starts such a client from zero.
	if err := rdb.Set(ctx, key, 3, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.PExpireAt(ctx, key, now.Add(end.Sub(now)/2)).Err(); err != nil {
		t.Fatal(err)
	}
	if st := inspectKey(t, r, key); st.Counted || st.Used != 0 || st.Blocked {
		t.Errorf("count from an earlier window used: %+v", st)
	}
}

func TestInspectFailsWithRedisDown(t *testing.T) {
	for alg, r := range inspectRules {
		if _, err := Inspect(context.Background(), offlineRedis(t), "inspect", r, testKey()); err == nil {
			t.Errorf("%s: no error with Redis down", alg)
		}
	}
}

func TestInspectRefusesUnknownAlgorithm(t *testing.T) {
	if _, err := Inspect(context.Background(), offlineRedis(t), "inspect", config.Rule{Algorithm: "leaky"}, testKey()); err == nil {
		t.Error("unknown algorithm accepted")
	}
}
