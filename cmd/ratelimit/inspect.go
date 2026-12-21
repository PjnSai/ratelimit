package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/PjnSai/ratelimit/internal/config"
	"github.com/PjnSai/ratelimit/internal/proxy"
)

// inspectTimeout is how long inspect waits for Redis. Someone is waiting at a
// terminal and nothing queues behind it, so it's longer than redis_timeout.
const inspectTimeout = 5 * time.Second

const inspectUsage = `usage: ratelimit inspect --rule <name> --ip <address>`

// inspect prints what Redis holds for one client under one rule. It never
// prints the IP or its hash and never writes to Redis (SPEC 6.8).
func inspect(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	ruleName := fs.String("rule", "", "")
	ipText := fs.String("ip", "", "")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("inspect: %w\n\n%s", err, inspectUsage)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("inspect takes no other arguments\n\n%s", inspectUsage)
	}
	known := config.KnownRules()
	if !slices.Contains(known, *ruleName) {
		return fmt.Errorf("--rule must be one of: %s", strings.Join(known, ", "))
	}
	// The value isn't quoted back in errors: it's a client's address.
	ip, err := netip.ParseAddr(*ipText)
	if err != nil || ip.Zone() != "" {
		return errors.New("--ip must be a plain IPv4 or IPv6 address")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	addrs, err := config.LoadAddresses()
	if err != nil {
		return err
	}
	// A rule missing from the rules file is counted under default, as the
	// proxy does.
	counted := *ruleName
	rule, ok := cfg.Settings.Rules[counted]
	if !ok {
		counted = config.RuleDefault
		rule = cfg.Settings.Rules[counted]
	}
	id, err := cfg.Hasher.Key(ip)
	if err != nil {
		return errors.New("--ip must be a plain IPv4 or IPv6 address")
	}

	rdb := redis.NewClient(addrs.RedisOptions())
	defer func() { _ = rdb.Close() }()
	ctx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	st, err := proxy.Inspect(ctx, rdb, counted, rule, proxy.Key(counted, id))
	if err != nil {
		return err
	}
	var report bytes.Buffer
	printState(&report, *ruleName, rule, st)
	_, err = report.WriteTo(out)
	return err
}

func printState(w *bytes.Buffer, asked string, r config.Rule, st proxy.State) {
	if asked != st.Rule {
		fmt.Fprintf(w, "%s isn't in the rules file, so its requests count under %s.\n", asked, st.Rule)
	}
	fmt.Fprintf(w, "rule:        %s (%s)\n", st.Rule, describeRule(r))

	switch st.Algorithm {
	case config.AlgTokenBucket:
		fmt.Fprintf(w, "tokens left: %.2f of %d\n", st.Tokens, r.Burst)
	case config.AlgFixedWindow:
		fmt.Fprintf(w, "used:        %d of %d this window\n", st.Used, r.Limit)
	case config.AlgSlidingLog:
		fmt.Fprintf(w, "used:        %d of %d in the last %s\n", st.Used, r.Limit, r.Per)
	}

	if st.Blocked {
		fmt.Fprintf(w, "blocked:     yes, next request allowed in %s\n", roundUp(st.RetryAfter))
	} else {
		fmt.Fprintf(w, "blocked:     no, %d more allowed now\n", st.Remaining)
	}

	if !st.Counted {
		fmt.Fprintln(w, "state:       nothing counted, full allowance")
	} else if !st.Reset.IsZero() {
		label := map[string]string{
			config.AlgTokenBucket: "full again: ",
			config.AlgFixedWindow: "window ends:",
			config.AlgSlidingLog:  "next slot:  ",
		}[st.Algorithm]
		fmt.Fprintf(w, "%s %s (in %s)\n", label, st.Reset.Format(time.DateTime+" UTC"), roundUp(st.Reset.Sub(st.Now)))
	}
	fmt.Fprintf(w, "redis time:  %s\n", st.Now.UTC().Format(time.DateTime+" UTC"))
}

func describeRule(r config.Rule) string {
	if r.Algorithm == config.AlgTokenBucket {
		return fmt.Sprintf("token_bucket, burst %d, %d every %s", r.Burst, r.Rate, r.Per)
	}
	return fmt.Sprintf("%s, %d per %s", r.Algorithm, r.Limit, r.Per)
}

// roundUp shows whole seconds, rounded up so "in 0s" never appears while a
// client is still waiting.
func roundUp(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return ((d + time.Second - 1) / time.Second) * time.Second
}
