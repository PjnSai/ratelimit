package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	compareLimit = 10
	// k6 sees each reply a moment after Redis counted the request, so two
	// allowed a full minute apart can look slightly closer together.
	clockSlack = 250 * time.Millisecond
)

// peak is the most requests one algorithm let through.
type peak struct{ burst, period int }

// burstWindow is what counts as a quick burst: 5s of a minute.
func burstWindow(period time.Duration) time.Duration { return period / 12 }

func compare(ctx context.Context, short bool) (string, error) {
	period := time.Minute
	if short {
		period = 15 * time.Second
	}
	rules, err := limitRules(compareLimit, period)
	if err != nil {
		return "", err
	}
	var table strings.Builder
	err = withStack(ctx, rules, func(s *stack) error {
		fmt.Fprintf(os.Stderr, "Sending traffic across a window edge, up to %s\n", 2*period+10*time.Second)
		points, err := s.k6(ctx, "compare.js",
			fmt.Sprintf("LIMIT=%d", compareLimit), fmt.Sprintf("PERIOD_SECONDS=%d", int(period.Seconds())))
		if err != nil {
			return err
		}
		if !short {
			if err := checkOnTime(points); err != nil {
				return err
			}
		}
		reqs, err := byAlgorithm(points)
		if err != nil {
			return err
		}
		peaks := findPeaks(reqs, period)
		burst := burstWindow(period)
		fmt.Fprintf(&table, "| Algorithm | Limit | Most in %gs | Most in %gs |\n|---|---|---|---|\n",
			burst.Seconds(), period.Seconds())
		for _, a := range algorithms {
			fmt.Fprintf(&table, "| %s | %d | %d | %d |\n", a, compareLimit, peaks[a].burst, peaks[a].period)
		}
		if short {
			return nil
		}
		if !crossesEdge(reqs["fixed_window"], period) {
			return errors.New("the traffic missed the window edge, so these numbers don't count: run it again")
		}
		return checkPeaks(peaks)
	})
	return table.String(), err
}

func findPeaks(reqs requests, period time.Duration) map[string]peak {
	peaks := map[string]peak{}
	for _, a := range algorithms {
		peaks[a] = peak{mostAllowed(reqs[a], burstWindow(period)), mostAllowed(reqs[a], period-clockSlack)}
	}
	return peaks
}

// crossesEdge reports whether enough requests were sent just before and just
// after a window edge to use up the limit on both sides.
func crossesEdge(reqs []request, period time.Duration) bool {
	edge := reqs[0].at.Truncate(period).Add(period)
	before, after := 0, 0
	for _, r := range reqs {
		switch gap := r.at.Sub(edge); {
		case gap < 0 && gap > -burstWindow(period):
			before++
		case gap >= 0 && gap < burstWindow(period):
			after++
		}
	}
	return before >= compareLimit && after >= compareLimit
}

// checkPeaks compares the results with what each algorithm should do.
func checkPeaks(peaks map[string]peak) error {
	var errs []error
	expect := func(algorithm, what string, got, low, high int) {
		if got < low || got > high {
			errs = append(errs, fmt.Errorf("%s let %d through in the %s, expected %d to %d", algorithm, got, what, low, high))
		}
	}
	const limit = compareLimit
	expect("fixed_window", "burst", peaks["fixed_window"].burst, 2*limit, 2*limit)
	expect("fixed_window", "period", peaks["fixed_window"].period, 2*limit, 2*limit)
	expect("sliding_log", "burst", peaks["sliding_log"].burst, limit, limit)
	expect("sliding_log", "period", peaks["sliding_log"].period, limit, limit)
	// The burst, plus what refills while it's being used.
	expect("token_bucket", "burst", peaks["token_bucket"].burst, limit, limit+1)
	expect("token_bucket", "period", peaks["token_bucket"].period, 2*limit-2, 2*limit)
	return errors.Join(errs...)
}
