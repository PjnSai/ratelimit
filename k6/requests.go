package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"
)

var algorithms = []string{"fixed_window", "sliding_log", "token_bucket"}

type request struct {
	at      time.Time // when the reply arrived, by k6's clock
	allowed bool
}

// requests holds what one k6 run sent, by algorithm and in time order.
type requests map[string][]request

// point is one measurement in k6's JSON output.
type point struct {
	Metric string
	Type   string
	Data   struct {
		Time  time.Time
		Value float64
		Tags  struct{ Algorithm, Phase, Method, Status, Check string }
	}
}

// readPoints reads k6's JSON output. It refuses a run with a failed check.
func readPoints(r io.Reader) ([]point, error) {
	var points []point
	lines := bufio.NewScanner(r)
	for lines.Scan() {
		var p point
		if err := json.Unmarshal(lines.Bytes(), &p); err != nil {
			return nil, fmt.Errorf("k6 output %q: %w", lines.Text(), err)
		}
		if p.Type != "Point" {
			continue
		}
		if p.Metric == "checks" && p.Data.Value != 1 {
			return nil, fmt.Errorf("check failed: %s", p.Data.Tags.Check)
		}
		points = append(points, p)
	}
	return points, lines.Err()
}

// checkOnTime refuses a run with requests k6 couldn't send when they were due.
// Short runs skip it, so a slow CI machine doesn't fail them.
func checkOnTime(points []point) error {
	for _, p := range points {
		if p.Metric == "dropped_iterations" && p.Data.Value > 0 {
			return errors.New("k6 couldn't send every request on time, so the computer was too busy")
		}
	}
	return nil
}

// sortRequests puts the requests in time order for each algorithm. It refuses
// a run with a reply that's neither allowed nor denied.
func sortRequests(points []point) (requests, error) {
	got := requests{}
	for _, p := range points {
		if p.Metric != "http_reqs" {
			continue
		}
		tags := p.Data.Tags
		if tags.Status != "200" && tags.Status != "429" {
			return nil, fmt.Errorf("%s: a request got status %s, want 200 or 429", tags.Algorithm, tags.Status)
		}
		got[tags.Algorithm] = append(got[tags.Algorithm], request{p.Data.Time, tags.Status == "200"})
	}
	for _, reqs := range got {
		slices.SortFunc(reqs, func(x, y request) int { return x.at.Compare(y.at) })
	}
	return got, nil
}

// byAlgorithm is sortRequests for a run that calls every algorithm. They must
// all have had the same number of requests.
func byAlgorithm(points []point) (requests, error) {
	got, err := sortRequests(points)
	if err != nil {
		return nil, err
	}
	want := len(got[algorithms[0]])
	for _, a := range algorithms {
		if n := len(got[a]); n == 0 || n != want {
			return nil, fmt.Errorf("%s got %d requests and %s got %d, want the same number", a, n, algorithms[0], want)
		}
	}
	return got, nil
}

// allowed counts the requests that got through.
func allowed(reqs []request) int {
	n := 0
	for _, r := range reqs {
		if r.allowed {
			n++
		}
	}
	return n
}

// mostAllowed returns the most requests that got through in any stretch of
// time this long. The requests must be in time order.
func mostAllowed(reqs []request, window time.Duration) int {
	most := 0
	var recent []time.Time
	for _, r := range reqs {
		if !r.allowed {
			continue
		}
		recent = append(recent, r.at)
		for r.at.Sub(recent[0]) >= window {
			recent = recent[1:]
		}
		most = max(most, len(recent))
	}
	return most
}
