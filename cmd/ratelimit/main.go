package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

const usage = `usage: ratelimit <command>

commands:
serve    run the proxy and the admin endpoints until stopped
health   check that a running instance answers on both of its ports
inspect  show one client's state for a rule: --rule <name> --ip <address>`

func main() {
	// Ctrl+C, or SIGTERM from docker stop, starts a graceful shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}

	logger := slog.New(slog.NewJSONHandler(out, nil))

	switch args[0] {
	case "serve":
		if len(args) > 1 {
			return fmt.Errorf("serve takes no arguments\n\n%s", usage)
		}
		return serve(ctx, logger)
	case "health":
		if len(args) > 1 {
			return fmt.Errorf("health takes no arguments\n\n%s", usage)
		}
		return health(ctx, out)
	case "inspect":
		return inspect(ctx, args[1:], out)
	default:
		return fmt.Errorf("unknown command %q\n\n%s", args[0], usage)
	}
}
