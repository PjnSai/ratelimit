package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

const (
	bucketsLimit = 10
	bucketsSent  = 4 * bucketsLimit // as in buckets.js
)

func buckets(ctx context.Context, _ bool) (string, error) {
	// A long period, so no window ends halfway.
	rules, err := limitRules(bucketsLimit, 24*time.Hour)
	if err != nil {
		return "", err
	}
	separate, err := countAllowed(ctx, rules, "k6/two-redis.yml")
	if err != nil {
		return "", fmt.Errorf("with a Redis each: %w", err)
	}
	shared, err := countAllowed(ctx, rules)
	if err != nil {
		return "", fmt.Errorf("with one Redis: %w", err)
	}

	table := fmt.Sprintf("| Redis | Limit | Sent | Allowed |\n|---|---|---|---|\n| One per limiter | %d | %d | %d |\n| One shared | %d | %d | %d |\n",
		bucketsLimit, bucketsSent, separate, bucketsLimit, bucketsSent, shared)
	return table, checkBuckets(separate, shared)
}

// countAllowed starts a copy of the stack and returns how many requests of
// one burst get through.
func countAllowed(ctx context.Context, rules string, overrides ...string) (int, error) {
	n := 0
	err := withStack(ctx, rules, func(s *stack) error {
		fmt.Fprintf(os.Stderr, "Sending %d requests against a limit of %d\n", bucketsSent, bucketsLimit)
		points, err := s.k6(ctx, "buckets.js", fmt.Sprintf("LIMIT=%d", bucketsLimit))
		if err != nil {
			return err
		}
		got, err := sortRequests(points)
		if err != nil {
			return err
		}
		reqs := got["sliding_log"]
		if len(reqs) != bucketsSent {
			return fmt.Errorf("%d requests were sent, want %d", len(reqs), bucketsSent)
		}
		n = allowed(reqs)

		// One limiter doing all the work would prove nothing.
		for _, name := range limiters {
			c, err := s.container(ctx, name)
			if err != nil {
				return err
			}
			entries, err := s.nginxLog(ctx, bucketsSent)
			if err != nil {
				return err
			}
			if used := answeredBy(entries, c.ip); used < bucketsLimit {
				return fmt.Errorf("%s answered %d of %d requests, want at least %d", name, used, bucketsSent, bucketsLimit)
			}
		}
		return nil
	}, overrides...)
	return n, err
}

func checkBuckets(separate, shared int) error {
	var errs []error
	if separate != 2*bucketsLimit {
		errs = append(errs, fmt.Errorf("a Redis each let %d through, expected %d", separate, 2*bucketsLimit))
	}
	if shared != bucketsLimit {
		errs = append(errs, fmt.Errorf("one Redis let %d through, expected %d", shared, bucketsLimit))
	}
	return errors.Join(errs...)
}
