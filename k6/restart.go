package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

var methods = []string{"GET", "HEAD", "POST"}

// outcome counts one method's requests during a run.
type outcome struct{ sent, failed int }

// restart replaces both limiters one at a time while requests keep coming, as
// when the rules change, then kills one without warning.
func restart(ctx context.Context, short bool) (string, error) {
	rolling, crash := 2*time.Minute, 40*time.Second
	if short {
		rolling, crash = time.Minute, 25*time.Second
	}
	rules, err := os.ReadFile(highRulesFile)
	if err != nil {
		return "", err
	}

	var table strings.Builder
	table.WriteString("| | GET sent | failed | HEAD sent | failed | POST sent | failed |\n|---|---|---|---|---|---|---|\n")
	err = withStack(ctx, string(rules), func(s *stack) error {
		fmt.Fprintf(os.Stderr, "Replacing each limiter in turn, with %s of traffic\n", rolling)
		points, err := s.during(ctx, rolling, func() error {
			for _, name := range limiters {
				if err := s.replace(ctx, name); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("rolling restart: %w", err)
		}
		if !short {
			if err := checkOnTime(points); err != nil {
				return fmt.Errorf("rolling restart: %w", err)
			}
		}
		got := outcomes(points)
		addOutcomes(&table, "Rolling restart", got)
		if err := checkRolling(got); err != nil {
			return err
		}

		fmt.Fprintf(os.Stderr, "Killing one limiter, with %s of traffic\n", crash)
		points, err = s.during(ctx, crash, func() error {
			_, err := s.compose(ctx, time.Minute, "kill", "-s", "KILL", limiters[0])
			return err
		})
		if err != nil {
			return fmt.Errorf("crash: %w", err)
		}
		addOutcomes(&table, "Crash", outcomes(points))
		return checkRecovered(points)
	})
	return table.String(), err
}

// during runs fn once both limiters are answering k6's traffic. It returns the
// traffic, which must last longer than fn.
func (s *stack) during(ctx context.Context, length time.Duration, fn func() error) ([]point, error) {
	before, err := s.nginxLog(ctx, 1)
	if err != nil {
		return nil, err
	}
	// Stops k6 too if fn fails.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var points []point
	var k6Err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		points, k6Err = s.k6(ctx, "restart.js", fmt.Sprintf("SECONDS=%d", int(length.Seconds())))
	}()
	stop := func(err error) ([]point, error) {
		cancel()
		<-done
		return nil, err
	}

	for _, name := range limiters {
		c, err := s.container(ctx, name)
		if err != nil {
			return stop(err)
		}
		if err := s.waitUntilUsed(ctx, c, before...); err != nil {
			return stop(fmt.Errorf("%s: %w", name, err))
		}
	}
	if err := fn(); err != nil {
		return stop(err)
	}
	select {
	case <-done:
		if k6Err == nil {
			k6Err = errors.New("the traffic ended too early, so this run doesn't count")
		}
	default:
	}
	<-done
	return points, k6Err
}

// replace swaps a limiter for a new container and waits until NGINX shares
// requests with it again. Without the wait, stopping the other one next could
// leave NGINX with nowhere to go.
func (s *stack) replace(ctx context.Context, name string) error {
	old, err := s.container(ctx, name)
	if err != nil {
		return err
	}
	if _, err := s.compose(ctx, 2*time.Minute, "up", "-d", "--no-deps", "--force-recreate", "--wait", name); err != nil {
		return err
	}
	c, err := s.container(ctx, name)
	if err != nil {
		return err
	}
	if c.id == old.id {
		return fmt.Errorf("%s wasn't replaced", name)
	}
	if err := s.waitUntilUsed(ctx, c); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

const (
	latest = 40 // how many of the newest requests waitUntilUsed looks at
	share  = 15 // how many of those a limiter in use answers
)

// waitUntilUsed returns once a limiter is answering its share of the latest
// requests, all of them newer than the ones in before.
func (s *stack) waitUntilUsed(ctx context.Context, c container, before ...logEntry) error {
	deadline := time.Now().Add(40 * time.Second)
	for {
		entries, err := s.nginxLog(ctx, latest)
		if err != nil {
			return err
		}
		if inUse(entries, before, c.ip) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("NGINX isn't sending it requests: it answered %d of the last %d", answeredBy(entries, c.ip), len(entries))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func inUse(entries, before []logEntry, ip string) bool {
	for _, e := range before {
		if slices.Contains(entries, e) {
			return false
		}
	}
	return len(entries) == latest && answeredBy(entries, ip) >= share
}

func outcomes(points []point) map[string]outcome {
	got := map[string]outcome{}
	for _, p := range points {
		if p.Metric != "http_reqs" {
			continue
		}
		o := got[p.Data.Tags.Method]
		o.sent++
		if p.Data.Tags.Status != "200" {
			o.failed++
		}
		got[p.Data.Tags.Method] = o
	}
	return got
}

func addOutcomes(table *strings.Builder, name string, got map[string]outcome) {
	fmt.Fprintf(table, "| %s |", name)
	for _, m := range methods {
		fmt.Fprintf(table, " %d | %d |", got[m].sent, got[m].failed)
	}
	table.WriteString("\n")
}

// checkRolling allows no failed GET or HEAD. NGINX never resends a POST that
// may have gone through, so those are only reported.
func checkRolling(got map[string]outcome) error {
	var errs []error
	for _, m := range methods {
		if got[m].sent == 0 {
			errs = append(errs, fmt.Errorf("no %s requests were sent", m))
		}
		if m != "POST" && got[m].failed > 0 {
			errs = append(errs, fmt.Errorf("%d of %d %s requests failed during the rolling restart, want none", got[m].failed, got[m].sent, m))
		}
	}
	return errors.Join(errs...)
}

// checkRecovered looks at the last 10 seconds after a crash. A few failures at
// the moment of the crash are expected, but not by then.
func checkRecovered(points []point) error {
	var last time.Time
	for _, p := range points {
		if p.Metric == "http_reqs" && p.Data.Time.After(last) {
			last = p.Data.Time
		}
	}
	var end []point
	for _, p := range points {
		if last.Sub(p.Data.Time) < 10*time.Second {
			end = append(end, p)
		}
	}
	for _, m := range methods {
		o := outcomes(end)[m]
		if o.sent == 0 || o.failed > 0 {
			return fmt.Errorf("after the crash, %d of the last %d %s requests failed, want none", o.failed, o.sent, m)
		}
	}
	return nil
}
