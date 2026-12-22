package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/PjnSai/ratelimit/internal/config"
)

// healthTimeout covers both checks. It's shorter than the health check
// timeout in docker-compose.yml, so a slow instance is reported by this
// command instead of the command being killed.
const healthTimeout = 2 * time.Second

// health is for Docker's health check, since the image has no shell or curl.
// It asks the admin port for /healthz and connects to the visitor port, and
// leaves Redis out because fail-open rules still work without it (ADR-42).
func health(ctx context.Context, out io.Writer) error {
	listen, admin, err := config.LoadListenAddresses()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	if err := errors.Join(checkAdmin(ctx, admin), checkVisitorPort(ctx, listen)); err != nil {
		return fmt.Errorf("unhealthy: %w", err)
	}
	_, err = fmt.Fprintln(out, "healthy")
	return err
}

func checkAdmin(ctx context.Context, addr string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+localAddr(addr)+"/healthz", nil)
	if err != nil {
		return fmt.Errorf("admin port: %w", err)
	}
	client := &http.Client{
		// A plain transport ignores HTTP_PROXY, so the check always reaches
		// this instance.
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("admin port: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("admin port: /healthz returned %d", resp.StatusCode)
	}
	return nil
}

// checkVisitorPort only connects. A real request would need a client address
// and would spend one of its tokens.
func checkVisitorPort(ctx context.Context, addr string) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", localAddr(addr))
	if err != nil {
		return fmt.Errorf("visitor port: %w", err)
	}
	_ = conn.Close()
	return nil
}

// localAddr turns an address to listen on into one to connect to. ":8080" and
// "0.0.0.0:8080" mean every interface, so loopback reaches them.
func localAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	ip, err := netip.ParseAddr(host)
	switch {
	case host == "" || err == nil && ip == netip.IPv4Unspecified():
		host = "127.0.0.1"
	case err == nil && ip == netip.IPv6Unspecified():
		host = "::1"
	}
	return net.JoinHostPort(host, port)
}
