package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/PjnSai/ratelimit/internal/config"
	"github.com/PjnSai/ratelimit/internal/proxy"
)

// redisInfoEvery is how often Redis's memory use and evictions are read
// (SPEC 6.9).
const redisInfoEvery = 15 * time.Second

func serve(ctx context.Context, logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	addrs, err := config.LoadAddresses()
	if err != nil {
		return err
	}
	logger.Info("config loaded",
		"env", cfg.Env,
		"rules_file", cfg.RulesFile,
		"rules", len(cfg.Settings.Rules),
	)

	rdb := redis.NewClient(addrs.RedisOptions())
	defer func() { _ = rdb.Close() }()
	m := proxy.NewMetrics()
	h, err := proxy.NewHandler(cfg.Settings, cfg.Hasher, rdb, addrs.Upstream, logger, m)
	if err != nil {
		return err
	}
	admin, err := proxy.NewAdmin(cfg.Settings, m, rdb)
	if err != nil {
		return err
	}

	// Both ports are opened before either is served, so a port that's taken
	// stops startup instead of leaving half the service running.
	var lc net.ListenConfig
	proxyLn, err := lc.Listen(ctx, "tcp", addrs.Listen)
	if err != nil {
		return fmt.Errorf("LISTEN_ADDR: %w", err)
	}
	adminLn, err := lc.Listen(ctx, "tcp", addrs.Admin)
	if err != nil {
		_ = proxyLn.Close()
		return fmt.Errorf("ADMIN_ADDR: %w", err)
	}

	servers := []*http.Server{
		newServer(h, cfg.Settings.Server, logger),
		newServer(admin, cfg.Settings.Server, logger),
	}
	listeners := []net.Listener{proxyLn, adminLn}
	stopped := make(chan error, len(servers))
	for i, srv := range servers {
		go func() { stopped <- srv.Serve(listeners[i]) }()
	}
	pollCtx, stopPolling := context.WithCancel(ctx)
	defer stopPolling()
	go m.PollRedis(pollCtx, rdb, redisInfoEvery, cfg.Settings.RedisTimeout, logger)
	logger.Info("listening", "proxy", proxyLn.Addr().String(), "admin", adminLn.Addr().String())

	timeout := cfg.Settings.Server.ShutdownTimeout
	select {
	case <-ctx.Done():
		logger.Info("shutting down", "timeout", timeout.String())
		return shutdown(servers, timeout)
	case err := <-stopped:
		return errors.Join(fmt.Errorf("server stopped: %w", err), shutdown(servers, timeout))
	}
}

func newServer(h http.Handler, s config.Server, logger *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: s.ReadHeaderTimeout,
		ReadTimeout:       s.ReadTimeout,
		WriteTimeout:      s.WriteTimeout,
		IdleTimeout:       s.IdleTimeout,
		MaxHeaderBytes:    s.MaxHeaderBytes,
		ErrorLog:          log.New(serverErrors{logger}, "", 0),
	}
}

// shutdown closes every listener at once, then gives in-flight requests up
// to timeout to finish (SPEC 6.6). Anything still running then is cut off.
func shutdown(servers []*http.Server, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	results := make(chan error, len(servers))
	for _, srv := range servers {
		go func() {
			err := srv.Shutdown(ctx)
			if err != nil {
				_ = srv.Close()
			}
			results <- err
		}()
	}
	var errs []error
	for range servers {
		if err := <-results; err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("in-flight requests cut off after %s: %w", timeout, errors.Join(errs...))
	}
	return nil
}

// serverErrors stands in for http.Server's error log. Its messages can hold
// the client's address (after a panic, for example), so only the fact that
// one happened is logged (SPEC 6.11).
type serverErrors struct {
	log *slog.Logger
}

func (e serverErrors) Write(p []byte) (int, error) {
	e.log.Warn("http server error")
	return len(p), nil
}
