package limiter_test

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"

	"github.com/PjnSai/ratelimit/limiter"
)

// Pinned by digest, the same as docker-compose.yml (TestComposeUsesTheSameRedisImage).
const redisImage = "redis:8-alpine@sha256:7c001f908c1ff6b7cb87fabf75dce17abea4de0f4a4a1e26d94a43a7c2a4ddb2"

// rdb is nil when the tests run with -short, and tests that need it skip.
var rdb *redis.Client

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests starts one Redis for the whole package. Each test uses its own keys,
// so tests can run in parallel against it.
func runTests(m *testing.M) int {
	flag.Parse()
	// Same convention as shortlink: -short skips anything that needs Docker.
	if testing.Short() {
		return m.Run()
	}
	// Testcontainers' ryuk helper holds a Docker connection and is pinned only
	// by tag. Without it, the deferred TerminateContainer does the clean-up;
	// after an interrupted run, remove leftovers by hand (see HANDOFF).
	if err := os.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true"); err != nil {
		log.Printf("turning off ryuk: %v", err)
		return 1
	}
	// Password per run, and published on loopback only, so nothing else on
	// the network can reach the test Redis while it runs.
	password := rand.Text()
	ctx := context.Background()
	c, err := tcredis.Run(ctx, redisImage,
		testcontainers.WithCmdArgs("--requirepass", password),
		testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) {
			hc.PortBindings = network.PortMap{
				network.MustParsePort("6379/tcp"): {{HostIP: netip.MustParseAddr("127.0.0.1")}},
			}
		}),
	)
	defer func() {
		if err := testcontainers.TerminateContainer(c); err != nil {
			log.Printf("stopping Redis: %v", err)
		}
	}()
	if err != nil {
		log.Printf("starting Redis (is Docker running?): %v", err)
		return 1
	}
	uri, err := c.ConnectionString(ctx)
	if err != nil {
		log.Printf("Redis address: %v", err)
		return 1
	}
	opt, err := redis.ParseURL(uri)
	if err != nil {
		log.Printf("Redis address: %v", err)
		return 1
	}
	opt.Password = password
	rdb = redis.NewClient(opt)
	defer func() { _ = rdb.Close() }()
	return m.Run()
}

func needRedis(t *testing.T) {
	t.Helper()
	if rdb == nil {
		t.Skip("needs Docker; run without -short")
	}
}

// offlineClient never reaches a server. It's for checks that must fail
// before any Redis call is made.
func offlineClient(t *testing.T) *redis.Client {
	t.Helper()
	c := redis.NewClient(&redis.Options{
		Addr:        "127.0.0.1:1",
		DialTimeout: 200 * time.Millisecond,
		MaxRetries:  -1,
	})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

type algorithm struct {
	name string
	// make builds a limiter allowing n requests per period. The token bucket
	// gets burst n and rate n, so all three start with the same allowance.
	make func(c redis.Scripter, n int, period time.Duration) (limiter.Limiter, error)
}

var algorithms = []algorithm{
	{"fixed_window", func(c redis.Scripter, n int, p time.Duration) (limiter.Limiter, error) {
		return limiter.NewFixedWindow(c, n, p)
	}},
	{"sliding_log", func(c redis.Scripter, n int, p time.Duration) (limiter.Limiter, error) {
		return limiter.NewSlidingLog(c, n, p)
	}},
	{"token_bucket", func(c redis.Scripter, n int, p time.Duration) (limiter.Limiter, error) {
		return limiter.NewTokenBucket(c, n, n, p)
	}},
}

func newLimiter(t *testing.T, a algorithm, c redis.Scripter, n int, period time.Duration) limiter.Limiter {
	t.Helper()
	l, err := a.make(c, n, period)
	if err != nil {
		t.Fatalf("new %s: %v", a.name, err)
	}
	return l
}

// runID keeps each run's keys apart, so leftovers from an earlier run against
// the same Redis can't change a result.
var runID = rand.Text()

func key(t *testing.T) string {
	return "rl:test:" + runID + ":" + t.Name()
}

func allow(t *testing.T, l limiter.Limiter, k string) limiter.Decision {
	t.Helper()
	d, err := l.Allow(context.Background(), k)
	if err != nil {
		t.Fatalf("Allow: %v", err)
	}
	return d
}

func redisNow(t *testing.T) time.Time {
	t.Helper()
	now, err := rdb.Time(context.Background()).Result()
	if err != nil {
		t.Fatalf("TIME: %v", err)
	}
	return now
}

// nextBoundary is the next fixed window boundary after now, by Redis time.
func nextBoundary(t *testing.T, window time.Duration) time.Time {
	t.Helper()
	ms, w := redisNow(t).UnixMilli(), window.Milliseconds()
	return time.UnixMilli(ms - ms%w + w)
}

// awayFromBoundary waits for a fresh window if the current one ends within
// margin, so a fixed window test isn't split across two windows.
func awayFromBoundary(t *testing.T, window, margin time.Duration) {
	t.Helper()
	next := nextBoundary(t, window)
	if wait := next.Sub(redisNow(t)); wait < margin {
		time.Sleep(wait + 10*time.Millisecond)
	}
}

// plantCount writes a fixed window counter that expires at expires.
func plantCount(t *testing.T, k string, count int, expires time.Time) {
	t.Helper()
	ctx := context.Background()
	if err := rdb.Set(ctx, k, count, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.PExpireAt(ctx, k, expires).Err(); err != nil {
		t.Fatal(err)
	}
}

func TestComposeUsesTheSameRedisImage(t *testing.T) {
	data, err := os.ReadFile("../docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	// Whole-line match, so a longer digest or tag can't pass by containing ours.
	for line := range strings.Lines(string(data)) {
		if strings.TrimSpace(line) == "image: "+redisImage {
			return
		}
	}
	t.Errorf("docker-compose.yml doesn't use %s; keep the two in step", redisImage)
}

func TestTestRedisNeedsThePassword(t *testing.T) {
	needRedis(t)
	opt := *rdb.Options()
	opt.Password = ""
	c := redis.NewClient(&opt)
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Ping(context.Background()).Err(); err == nil {
		t.Error("PING without the password succeeded")
	}
}

func TestConstructorsRejectBadSettings(t *testing.T) {
	c := offlineClient(t)
	var (
		nilClient  *redis.Client
		nilCluster *redis.ClusterClient
		nilRing    *redis.Ring
	)
	cases := []struct {
		name string
		make func() error
		want error
	}{
		{"fixed nil client", func() error { _, err := limiter.NewFixedWindow(nil, 1, time.Second); return err }, limiter.ErrNoClient},
		{"fixed nil *redis.Client", func() error { _, err := limiter.NewFixedWindow(nilClient, 1, time.Second); return err }, limiter.ErrNoClient},
		{"fixed zero limit", func() error { _, err := limiter.NewFixedWindow(c, 0, time.Second); return err }, limiter.ErrBadCount},
		{"fixed negative limit", func() error { _, err := limiter.NewFixedWindow(c, -1, time.Second); return err }, limiter.ErrBadCount},
		{"fixed zero window", func() error { _, err := limiter.NewFixedWindow(c, 1, 0); return err }, limiter.ErrBadPeriod},
		{"fixed window under 1ms", func() error { _, err := limiter.NewFixedWindow(c, 1, 999*time.Microsecond); return err }, limiter.ErrBadPeriod},
		{"fixed window not whole ms", func() error { _, err := limiter.NewFixedWindow(c, 1, 1500*time.Microsecond); return err }, limiter.ErrBadPeriod},
		{"log nil client", func() error { _, err := limiter.NewSlidingLog(nil, 1, time.Second); return err }, limiter.ErrNoClient},
		{"log nil *redis.ClusterClient", func() error { _, err := limiter.NewSlidingLog(nilCluster, 1, time.Second); return err }, limiter.ErrNoClient},
		{"log zero limit", func() error { _, err := limiter.NewSlidingLog(c, 0, time.Second); return err }, limiter.ErrBadCount},
		{"log negative window", func() error { _, err := limiter.NewSlidingLog(c, 1, -time.Second); return err }, limiter.ErrBadPeriod},
		{"log over the cap", func() error { _, err := limiter.NewSlidingLog(c, limiter.MaxLogLimit+1, time.Second); return err }, limiter.ErrLogTooLong},
		{"bucket nil client", func() error { _, err := limiter.NewTokenBucket(nil, 1, 1, time.Second); return err }, limiter.ErrNoClient},
		{"bucket nil *redis.Ring", func() error { _, err := limiter.NewTokenBucket(nilRing, 1, 1, time.Second); return err }, limiter.ErrNoClient},
		{"bucket zero burst", func() error { _, err := limiter.NewTokenBucket(c, 0, 1, time.Second); return err }, limiter.ErrBadCount},
		{"bucket zero rate", func() error { _, err := limiter.NewTokenBucket(c, 1, 0, time.Second); return err }, limiter.ErrBadCount},
		{"bucket period not whole ms", func() error { _, err := limiter.NewTokenBucket(c, 1, 1, time.Second+time.Nanosecond); return err }, limiter.ErrBadPeriod},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.make(); !errors.Is(err, tc.want) {
				t.Errorf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestConstructorsAcceptBoundaryValues(t *testing.T) {
	c := offlineClient(t)
	if _, err := limiter.NewSlidingLog(c, limiter.MaxLogLimit, time.Millisecond); err != nil {
		t.Errorf("sliding log at the cap with a 1ms window: %v", err)
	}
	if _, err := limiter.NewFixedWindow(c, 1, time.Millisecond); err != nil {
		t.Errorf("fixed window of 1ms: %v", err)
	}
	if _, err := limiter.NewTokenBucket(c, 1, 1, 24*time.Hour); err != nil {
		t.Errorf("token bucket over 24h: %v", err)
	}
}

func TestEmptyKeyRefused(t *testing.T) {
	c := offlineClient(t)
	for _, a := range algorithms {
		t.Run(a.name, func(t *testing.T) {
			l := newLimiter(t, a, c, 1, time.Minute)
			if _, err := l.Allow(context.Background(), ""); !errors.Is(err, limiter.ErrEmptyKey) {
				t.Errorf("error = %v, want ErrEmptyKey", err)
			}
		})
	}
}

// Runs without Redis: a refused key never reaches it, and an accepted one
// fails on the offline client instead.
func TestKeyLengthLimit(t *testing.T) {
	c := offlineClient(t)
	for _, a := range algorithms {
		t.Run(a.name, func(t *testing.T) {
			l := newLimiter(t, a, c, 1, time.Minute)
			long := strings.Repeat("k", limiter.MaxKeyLength+1)
			if _, err := l.Allow(context.Background(), long); !errors.Is(err, limiter.ErrKeyTooLong) {
				t.Errorf("%d-byte key: error = %v, want ErrKeyTooLong", len(long), err)
			}
			atLimit := strings.Repeat("k", limiter.MaxKeyLength)
			if _, err := l.Allow(context.Background(), atLimit); errors.Is(err, limiter.ErrKeyTooLong) {
				t.Errorf("%d-byte key refused as too long", len(atLimit))
			}
		})
	}
}

func TestErrorsWhenRedisIsUnreachable(t *testing.T) {
	c := offlineClient(t)
	for _, a := range algorithms {
		t.Run(a.name, func(t *testing.T) {
			l := newLimiter(t, a, c, 1, time.Minute)
			if _, err := l.Allow(context.Background(), key(t)); err == nil {
				t.Error("no error with Redis unreachable")
			}
		})
	}
}

func TestCancelledContextReturnsItsError(t *testing.T) {
	needRedis(t)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, a := range algorithms {
		t.Run(a.name, func(t *testing.T) {
			l := newLimiter(t, a, rdb, 1, time.Minute)
			if _, err := l.Allow(cancelled, key(t)); !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want context.Canceled", err)
			}
		})
	}
}

func TestExactLimitThenOneOver(t *testing.T) {
	needRedis(t)
	const limit = 5
	for _, a := range algorithms {
		t.Run(a.name, func(t *testing.T) {
			t.Parallel()
			awayFromBoundary(t, time.Hour, 5*time.Second)
			l, k := newLimiter(t, a, rdb, limit, time.Hour), key(t)

			for i := range limit {
				d := allow(t, l, k)
				if !d.Allowed || d.Remaining != limit-1-i || d.Limit != limit || d.RetryAfter != 0 {
					t.Fatalf("request %d: %+v, want allowed with %d remaining", i+1, d, limit-1-i)
				}
			}
			for i := range 2 {
				d := allow(t, l, k)
				if d.Allowed || d.Remaining != 0 || d.Limit != limit || d.RetryAfter <= 0 {
					t.Fatalf("request %d over the limit: %+v, want denied with a retry time", i+1, d)
				}
			}
		})
	}
}

func TestEveryKeyHasAnExpiry(t *testing.T) {
	needRedis(t)
	const period = 10 * time.Second
	for _, a := range algorithms {
		t.Run(a.name, func(t *testing.T) {
			t.Parallel()
			l, k := newLimiter(t, a, rdb, 1, period), key(t)
			for _, step := range []string{"allowed", "denied"} {
				allow(t, l, k)
				ttl, err := rdb.PTTL(context.Background(), k).Result()
				if err != nil {
					t.Fatal(err)
				}
				// -1 means no expiry, -2 means no key.
				if ttl <= 0 || ttl > period {
					t.Errorf("after %s request: PTTL = %v, want between 0 and %v", step, ttl, period)
				}
			}
		})
	}
}

func TestKeysDisappearAfterThePeriod(t *testing.T) {
	needRedis(t)
	const period = time.Second
	for _, a := range algorithms {
		t.Run(a.name, func(t *testing.T) {
			t.Parallel()
			l, k := newLimiter(t, a, rdb, 3, period), key(t)
			allow(t, l, k)
			time.Sleep(period + 100*time.Millisecond)
			n, err := rdb.Exists(context.Background(), k).Result()
			if err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Errorf("key still exists %v after the last request", period+100*time.Millisecond)
			}
		})
	}
}

// Uses its own database so it can count every key the script wrote.
func TestTouchesOnlyItsOwnKey(t *testing.T) {
	needRedis(t)
	opt := *rdb.Options()
	opt.DB = 1
	c := redis.NewClient(&opt)
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()

	for _, a := range algorithms {
		t.Run(a.name, func(t *testing.T) {
			if err := c.FlushDB(ctx).Err(); err != nil {
				t.Fatal(err)
			}
			l := newLimiter(t, a, c, 2, time.Minute)
			for range 3 {
				if _, err := l.Allow(ctx, "rl:only"); err != nil {
					t.Fatal(err)
				}
			}
			keys, err := c.Keys(ctx, "*").Result()
			if err != nil {
				t.Fatal(err)
			}
			if len(keys) != 1 || keys[0] != "rl:only" {
				t.Errorf("keys = %v, want only rl:only", keys)
			}
		})
	}
}

// Two clients stand in for two proxy instances sharing one Redis.
func TestConcurrentChecksNeverExceedTheLimit(t *testing.T) {
	needRedis(t)
	const limit, workers, each = 25, 40, 5
	second := redis.NewClient(rdb.Options())
	t.Cleanup(func() { _ = second.Close() })

	for _, a := range algorithms {
		t.Run(a.name, func(t *testing.T) {
			t.Parallel()
			awayFromBoundary(t, time.Hour, 10*time.Second)
			instances := []limiter.Limiter{
				newLimiter(t, a, rdb, limit, time.Hour),
				newLimiter(t, a, second, limit, time.Hour),
			}
			k := key(t)

			var allowed, failed atomic.Int64
			var wg sync.WaitGroup
			for w := range workers {
				wg.Go(func() {
					l := instances[w%2]
					for range each {
						d, err := l.Allow(context.Background(), k)
						if err != nil {
							failed.Add(1)
							continue
						}
						if d.Allowed {
							allowed.Add(1)
						}
					}
				})
			}
			wg.Wait()

			if failed.Load() != 0 {
				t.Fatalf("%d checks returned an error", failed.Load())
			}
			if got := allowed.Load(); got != limit {
				t.Errorf("allowed %d of %d requests, want exactly %d", got, workers*each, limit)
			}
		})
	}
}

func TestRecoversAfterScriptFlush(t *testing.T) {
	needRedis(t)
	ctx := context.Background()
	for _, a := range algorithms {
		t.Run(a.name, func(t *testing.T) {
			awayFromBoundary(t, time.Hour, 5*time.Second)
			l, k := newLimiter(t, a, rdb, 3, time.Hour), key(t)
			allow(t, l, k)

			// Same effect on the script cache as a Redis restart.
			if err := rdb.ScriptFlush(ctx).Err(); err != nil {
				t.Fatal(err)
			}
			d := allow(t, l, k)
			if !d.Allowed || d.Remaining != 1 {
				t.Errorf("after SCRIPT FLUSH: %+v, want allowed with 1 remaining (count kept)", d)
			}
		})
	}
}

func TestFixedWindowResetAndRollOver(t *testing.T) {
	needRedis(t)
	t.Parallel()
	const window = 2 * time.Second
	awayFromBoundary(t, window, time.Second)
	l, err := limiter.NewFixedWindow(rdb, 2, window)
	if err != nil {
		t.Fatal(err)
	}
	k := key(t)

	first := allow(t, l, k)
	if first.Reset.UnixMilli()%window.Milliseconds() != 0 {
		t.Errorf("Reset %v isn't on a window boundary", first.Reset)
	}
	allow(t, l, k)

	now := redisNow(t)
	denied := allow(t, l, k)
	if denied.Allowed {
		t.Fatal("third request allowed with a limit of 2")
	}
	if !denied.Reset.Equal(first.Reset) {
		t.Errorf("Reset changed within a window: %v then %v", first.Reset, denied.Reset)
	}
	// RetryAfter should point at the window's end, give or take a round trip.
	if gap := now.Add(denied.RetryAfter).Sub(denied.Reset).Abs(); gap > 50*time.Millisecond {
		t.Errorf("now + RetryAfter is %v away from Reset", gap)
	}

	time.Sleep(denied.RetryAfter + 20*time.Millisecond)
	d := allow(t, l, k)
	if !d.Allowed || d.Remaining != 1 || !d.Reset.Equal(first.Reset.Add(window)) {
		t.Errorf("next window: %+v, want allowed, 1 remaining, Reset one window later", d)
	}
}

// At a boundary Redis can still show last window's key, because it judges
// expiry by when the script started. Its expiry is before this window's end,
// and the script must not carry its count over.
func TestFixedWindowIgnoresAnotherWindowsCount(t *testing.T) {
	needRedis(t)
	t.Parallel()
	const window = time.Minute
	awayFromBoundary(t, window, 5*time.Second)
	l, err := limiter.NewFixedWindow(rdb, 3, window)
	if err != nil {
		t.Fatal(err)
	}
	k := key(t)
	end := nextBoundary(t, window)
	plantCount(t, k, 3, end.Add(-2*time.Second))

	d := allow(t, l, k)
	if !d.Allowed || d.Remaining != 2 || !d.Reset.Equal(end) {
		t.Errorf("%+v, want allowed, 2 remaining, Reset %v (old count ignored)", d, end)
	}
}

// If Redis's clock steps back, the key's expiry is later than the window the
// script now thinks it's in. The count must be kept, not reset to zero.
func TestFixedWindowKeepsCountWhenClockStepsBack(t *testing.T) {
	needRedis(t)
	t.Parallel()
	const window = time.Minute
	awayFromBoundary(t, window, 5*time.Second)
	l, err := limiter.NewFixedWindow(rdb, 3, window)
	if err != nil {
		t.Fatal(err)
	}
	k := key(t)
	later := nextBoundary(t, window).Add(window)
	plantCount(t, k, 3, later)

	d := allow(t, l, k)
	if d.Allowed || !d.Reset.Equal(later) {
		t.Errorf("%+v, want denied with Reset %v (count and window kept)", d, later)
	}
	ttl, err := rdb.PTTL(context.Background(), k).Result()
	if err != nil {
		t.Fatal(err)
	}
	if ttl <= window {
		t.Errorf("PTTL = %v, want the later expiry kept (over %v)", ttl, window)
	}
}

// The known weakness of a fixed window, shown on purpose (SPEC 10 item 1):
// a full limit just before a boundary and another just after it all get
// through, while a sliding log over the same window doesn't allow it.
func TestBoundaryBurst(t *testing.T) {
	needRedis(t)
	t.Parallel()
	const limit, window = 5, 2 * time.Second

	// burstOnce sends half the burst just before a boundary and half just
	// after. ok is false if the first half ran past the boundary.
	burstOnce := func(t *testing.T, l limiter.Limiter, k string) (allowed int, span time.Duration, ok bool) {
		boundary := nextBoundary(t, window)
		if boundary.Sub(redisNow(t)) < 500*time.Millisecond {
			boundary = boundary.Add(window)
		}
		time.Sleep(boundary.Sub(redisNow(t)) - 400*time.Millisecond)
		start := redisNow(t)
		for range limit {
			if allow(t, l, k).Allowed {
				allowed++
			}
		}
		if redisNow(t).After(boundary) {
			return 0, 0, false
		}
		time.Sleep(boundary.Sub(redisNow(t)) + 50*time.Millisecond)
		for range limit {
			if allow(t, l, k).Allowed {
				allowed++
			}
		}
		return allowed, redisNow(t).Sub(start), true
	}
	// A slow machine can overrun the boundary while setting up; that says
	// nothing about the limiter, so try again with a fresh key.
	burst := func(t *testing.T, l limiter.Limiter, k string) (int, time.Duration) {
		for attempt := range 3 {
			if allowed, span, ok := burstOnce(t, l, fmt.Sprintf("%s:%d", k, attempt)); ok {
				return allowed, span
			}
		}
		t.Fatal("first half of the burst ran past the boundary three times; machine too slow for this test")
		return 0, 0
	}

	t.Run("fixed_window lets twice the limit through", func(t *testing.T) {
		t.Parallel()
		l, err := limiter.NewFixedWindow(rdb, limit, window)
		if err != nil {
			t.Fatal(err)
		}
		got, span := burst(t, l, key(t))
		if got != 2*limit || span >= window {
			t.Errorf("allowed %d in %v, want %d inside one window", got, span, 2*limit)
		}
	})
	t.Run("sliding_log holds the limit", func(t *testing.T) {
		t.Parallel()
		l, err := limiter.NewSlidingLog(rdb, limit, window)
		if err != nil {
			t.Fatal(err)
		}
		if got, span := burst(t, l, key(t)); got != limit {
			t.Errorf("allowed %d in %v, want %d", got, span, limit)
		}
	})
	t.Run("token_bucket stays near the limit", func(t *testing.T) {
		t.Parallel()
		l, err := limiter.NewTokenBucket(rdb, limit, limit, window)
		if err != nil {
			t.Fatal(err)
		}
		// About 0.5s passes between the halves, which refills about one token.
		if got, span := burst(t, l, key(t)); got > limit+2 {
			t.Errorf("allowed %d in %v, want at most %d", got, span, limit+2)
		}
	})
}

func TestSlidingLogDoesNotRecordDenials(t *testing.T) {
	needRedis(t)
	t.Parallel()
	const limit = 3
	l, err := limiter.NewSlidingLog(rdb, limit, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	k := key(t)
	for range limit + 10 {
		allow(t, l, k)
	}
	n, err := rdb.ZCard(context.Background(), k).Result()
	if err != nil {
		t.Fatal(err)
	}
	if n != limit {
		t.Errorf("log holds %d entries after %d requests, want %d", n, limit+10, limit)
	}
}

func TestSlidingLogResetIsWhenTheOldestEntryLeaves(t *testing.T) {
	needRedis(t)
	t.Parallel()
	const window = time.Second
	l, err := limiter.NewSlidingLog(rdb, 2, window)
	if err != nil {
		t.Fatal(err)
	}
	k := key(t)

	before := redisNow(t)
	first := allow(t, l, k)
	if first.Reset.Before(before.Add(window)) || first.Reset.After(before.Add(window+50*time.Millisecond)) {
		t.Errorf("Reset = %v, want about one window after %v", first.Reset, before)
	}
	time.Sleep(300 * time.Millisecond)
	allow(t, l, k)

	now := redisNow(t)
	denied := allow(t, l, k)
	if denied.Allowed || !denied.Reset.Equal(first.Reset) {
		t.Errorf("denied: %+v, want Reset %v (first entry + window)", denied, first.Reset)
	}
	if gap := now.Add(denied.RetryAfter).Sub(denied.Reset).Abs(); gap > 50*time.Millisecond {
		t.Errorf("now + RetryAfter is %v away from Reset", gap)
	}

	// Once the first entry leaves, exactly one slot is free.
	time.Sleep(denied.RetryAfter + 20*time.Millisecond)
	if d := allow(t, l, k); !d.Allowed || d.Remaining != 0 {
		t.Errorf("after the oldest entry left: %+v, want allowed with 0 remaining", d)
	}
	if d := allow(t, l, k); d.Allowed {
		t.Error("second request allowed while the other entry is still in the window")
	}
}

func TestSlidingLogTrimsOldEntries(t *testing.T) {
	needRedis(t)
	t.Parallel()
	const window = 500 * time.Millisecond
	l, err := limiter.NewSlidingLog(rdb, 4, window)
	if err != nil {
		t.Fatal(err)
	}
	k := key(t)
	for range 4 {
		allow(t, l, k)
	}
	time.Sleep(window + 50*time.Millisecond)

	d := allow(t, l, k)
	n, err := rdb.ZCard(context.Background(), k).Result()
	if err != nil {
		t.Fatal(err)
	}
	if !d.Allowed || d.Remaining != 3 || n != 1 {
		t.Errorf("after a full window: %+v with %d entries, want allowed, 3 remaining, 1 entry", d, n)
	}
}

func TestTokenBucketRefill(t *testing.T) {
	needRedis(t)
	t.Parallel()
	// One token every 100ms.
	const burst, rate, period = 3, 10, time.Second
	const perToken = period / rate
	l, err := limiter.NewTokenBucket(rdb, burst, rate, period)
	if err != nil {
		t.Fatal(err)
	}
	k := key(t)
	for range burst {
		allow(t, l, k)
	}

	now := redisNow(t)
	denied := allow(t, l, k)
	if denied.Allowed || denied.RetryAfter <= 0 || denied.RetryAfter > perToken {
		t.Fatalf("empty bucket: %+v, want denied with RetryAfter up to %v", denied, perToken)
	}
	// Reset is when the bucket is full again: about burst tokens from empty.
	if full := now.Add(burst * perToken); denied.Reset.Sub(full).Abs() > 50*time.Millisecond {
		t.Errorf("Reset = %v, want about %v", denied.Reset, full)
	}

	time.Sleep(denied.RetryAfter + 10*time.Millisecond)
	if d := allow(t, l, k); !d.Allowed || d.Remaining != 0 {
		t.Errorf("after RetryAfter: %+v, want allowed with 0 remaining", d)
	}
	if d := allow(t, l, k); d.Allowed {
		t.Error("allowed again straight away; only one token should have come back")
	}
}

func TestTokenBucketNeverHoldsMoreThanBurst(t *testing.T) {
	needRedis(t)
	t.Parallel()
	const burst = 2
	l, err := limiter.NewTokenBucket(rdb, burst, 10, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	k := key(t)
	allow(t, l, k)
	// Long enough to earn 5 tokens if nothing capped them.
	time.Sleep(500 * time.Millisecond)

	allowed := 0
	for range 5 {
		if allow(t, l, k).Allowed {
			allowed++
		}
	}
	if allowed != burst {
		t.Errorf("allowed %d after a long idle, want burst %d", allowed, burst)
	}
}

// The bucket keeps tokens to a millionth. 0.9999996 is within half a
// millionth of 1, so it counts as a whole token. At one token a day, the
// moments between planting and checking add far less than the gap.
func TestTokenBucketRoundsToMillionths(t *testing.T) {
	needRedis(t)
	t.Parallel()
	l, err := limiter.NewTokenBucket(rdb, 1, 1, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	k := key(t)
	ctx := context.Background()
	if err := rdb.HSet(ctx, k, "tokens", "0.9999996", "ts", redisNow(t).UnixMicro()).Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.Expire(ctx, k, time.Hour).Err(); err != nil {
		t.Fatal(err)
	}

	if d := allow(t, l, k); !d.Allowed {
		t.Errorf("%+v, want allowed: 0.9999996 tokens round to 1", d)
	}
}
