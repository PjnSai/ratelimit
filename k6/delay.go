package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
)

const (
	delayRate   = 100 // requests a second, as in delay.js
	delayTarget = 5.0 // ms added at p95 (SPEC 4)
)

// timing sums up how long the replies in one run took, in milliseconds.
type timing struct{ p50, p95, p99 float64 }

func delay(ctx context.Context, short bool) (string, error) {
	runs, warmup, measure := 3, 10, 60
	if short {
		runs, warmup, measure = 1, 1, 3
	} else if err := checkNothingElseRuns(ctx); err != nil {
		return "", err
	}
	rules, err := os.ReadFile(highRulesFile)
	if err != nil {
		return "", err
	}

	var direct, through []timing
	err = withStack(ctx, string(rules), func(s *stack) error {
		one := func(route string) (timing, error) {
			points, err := s.k6(ctx, "delay.js", "ROUTE="+route,
				fmt.Sprintf("WARMUP_SECONDS=%d", warmup), fmt.Sprintf("MEASURE_SECONDS=%d", measure))
			if err != nil {
				return timing{}, err
			}
			if short {
				return readTiming(points)
			}
			if err := checkOnTime(points); err != nil {
				return timing{}, err
			}
			if err := checkMeasured(points, measure*delayRate); err != nil {
				return timing{}, err
			}
			return readTiming(points)
		}
		for i := range runs {
			fmt.Fprintf(os.Stderr, "Run %d of %d: straight to the upstream, then through the limiter\n", i+1, runs)
			d, err := one("direct")
			if err != nil {
				return fmt.Errorf("direct: %w", err)
			}
			t, err := one("through")
			if err != nil {
				return fmt.Errorf("through the limiter: %w", err)
			}
			direct, through = append(direct, d), append(through, t)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return delayTable(direct, through), nil
}

// checkNothingElseRuns stops a run whose timings would be skewed by another
// copy of the stack.
func checkNothingElseRuns(ctx context.Context) error {
	out, err := docker(ctx, []string{"ps", "--format", `{{.Label "com.docker.compose.project"}}`})
	if err != nil {
		return err
	}
	for _, p := range strings.Fields(out) {
		if p == "ratelimit" || p == "ratelimit-test" {
			return fmt.Errorf("the %s stack is running and would slow this down: stop it first (docker compose -p %s stop)", p, p)
		}
	}
	return nil
}

// checkMeasured refuses a run that didn't measure as many requests as planned.
func checkMeasured(points []point, want int) error {
	// k6 can start one request more or less at the very end.
	if n := len(measured(points)); n < want-1 || n > want+1 {
		return fmt.Errorf("%d requests were measured, want %d", n, want)
	}
	return nil
}

func readTiming(points []point) (timing, error) {
	ms := measured(points)
	if len(ms) == 0 {
		return timing{}, errors.New("no requests were measured")
	}
	return timing{percentile(ms, 50), percentile(ms, 95), percentile(ms, 99)}, nil
}

// measured returns how long each reply took, fastest first, without the
// warm-up.
func measured(points []point) []float64 {
	var ms []float64
	for _, p := range points {
		if p.Metric == "http_req_duration" && p.Data.Tags.Phase == "measure" {
			ms = append(ms, p.Data.Value)
		}
	}
	slices.Sort(ms)
	return ms
}

// percentile returns the value that p% of the sorted values don't go over.
func percentile(sorted []float64, p float64) float64 {
	return sorted[int(math.Ceil(p/100*float64(len(sorted))))-1]
}

func delayTable(direct, through []timing) string {
	var b strings.Builder
	b.WriteString("| Run | Direct p50 | p95 | p99 | Through p50 | p95 | p99 | Added at p95 |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|\n")
	added := make([]float64, len(direct))
	for i, d := range direct {
		t := through[i]
		added[i] = t.p95 - d.p95
		fmt.Fprintf(&b, "| %d | %.2f | %.2f | %.2f | %.2f | %.2f | %.2f | %.2f |\n",
			i+1, d.p50, d.p95, d.p99, t.p50, t.p95, t.p99, added[i])
	}
	slices.Sort(added)
	middle := percentile(added, 50)
	result := "met"
	if middle >= delayTarget {
		result = "missed"
	}
	fmt.Fprintf(&b, "\nTimes are in ms. Added at p95: %.2f (middle run, all from %.2f to %.2f). The target of under %g was %s.\n",
		middle, added[0], added[len(added)-1], delayTarget, result)
	return b.String()
}
