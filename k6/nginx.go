package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var limiters = []string{"ratelimit-1", "ratelimit-2"}

type container struct{ id, ip string }

// container finds a limiter's container and its address on NGINX's network.
func (s *stack) container(ctx context.Context, service string) (container, error) {
	out, err := s.compose(ctx, time.Minute, "ps", "-q", service)
	if err != nil {
		return container{}, err
	}
	id := strings.TrimSpace(out)
	if id == "" {
		return container{}, fmt.Errorf("%s isn't running", service)
	}
	ip, err := docker(ctx, []string{
		"inspect", "-f", `{{(index .NetworkSettings.Networks "` + project + `_ratelimit").IPAddress}}`, id,
	})
	return container{id, strings.TrimSpace(ip)}, err
}

type logEntry struct {
	// Every limiter NGINX tried for one request. The last one answered.
	Upstream  string `json:"upstream"`
	RequestID string `json:"request_id"`
}

// nginxLog returns up to the last n requests NGINX logged.
func (s *stack) nginxLog(ctx context.Context, n int) ([]logEntry, error) {
	out, err := s.compose(ctx, time.Minute, "logs", "--no-color", "--no-log-prefix", "--tail", strconv.Itoa(n), "nginx")
	if err != nil {
		return nil, err
	}
	var entries []logEntry
	for line := range strings.Lines(out) {
		var e logEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return nil, fmt.Errorf("NGINX log line %q: %w", line, err)
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// answeredBy counts the requests answered by the limiter at ip.
func answeredBy(entries []logEntry, ip string) int {
	n := 0
	for _, e := range entries {
		tried := strings.Split(e.Upstream, ", ")
		if tried[len(tried)-1] == ip+":8080" {
			n++
		}
	}
	return n
}
