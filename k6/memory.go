package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// counters finds each algorithm's counters. There's one client, so each
// matches one key.
var counters = map[string]string{ //nolint:gosec // rule names, not credentials
	"fixed_window": "rl:default:*",
	"sliding_log":  "rl:manage:*",
	"token_bucket": "rl:redirect:*",
}

func memory(ctx context.Context, short bool) (string, error) {
	limits := []int{10, 100, 1000}
	if short {
		limits = limits[:1]
	}
	used := map[string][]string{}
	for _, limit := range limits {
		// A long period, so nothing expires or refills before it's measured.
		rules, err := limitRules(limit, 24*time.Hour)
		if err != nil {
			return "", err
		}
		err = withStack(ctx, rules, func(s *stack) error {
			fmt.Fprintf(os.Stderr, "Using up a limit of %d\n", limit)
			points, err := s.k6(ctx, "fill.js", fmt.Sprintf("LIMIT=%d", limit))
			if err != nil {
				return err
			}
			reqs, err := byAlgorithm(points)
			if err != nil {
				return err
			}
			for _, a := range algorithms {
				if n := allowed(reqs[a]); n != limit {
					return fmt.Errorf("%s allowed %d requests, want %d: if it has just gone midnight UTC, run it again", a, n, limit)
				}
				size, err := s.keySize(ctx, counters[a])
				if err != nil {
					return fmt.Errorf("%s: %w", a, err)
				}
				used[a] = append(used[a], strconv.Itoa(size))
			}
			return nil
		})
		if err != nil {
			return "", err
		}
	}

	var table strings.Builder
	table.WriteString("| Bytes per client |")
	for _, limit := range limits {
		fmt.Fprintf(&table, " Limit %d |", limit)
	}
	fmt.Fprintf(&table, "\n|---|%s\n", strings.Repeat("---|", len(limits)))
	for _, a := range algorithms {
		fmt.Fprintf(&table, "| %s | %s |\n", a, strings.Join(used[a], " | "))
	}
	return table.String(), nil
}

// keySize returns the bytes Redis uses for the one key matching pattern.
func (s *stack) keySize(ctx context.Context, pattern string) (int, error) {
	out, err := s.redis(ctx, "--raw", "keys", pattern)
	if err != nil {
		return 0, err
	}
	keys := strings.Fields(out)
	if len(keys) != 1 {
		return 0, fmt.Errorf("found %d keys, want 1", len(keys))
	}
	// SAMPLES 0 counts every entry instead of estimating from a few.
	out, err = s.redis(ctx, "--raw", "memory", "usage", keys[0], "samples", "0")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}
