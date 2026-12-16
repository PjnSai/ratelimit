package main

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
)

const usage = `usage: ratelimit <command>

commands:
  serve    check the rules file and exit (the proxy isn't built yet)`

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}

	logger := slog.New(slog.NewJSONHandler(out, nil))

	switch args[0] {
	case "serve":
		if len(args) > 1 {
			return fmt.Errorf("serve takes no arguments\n\n%s", usage)
		}
		return serve(logger)
	default:
		return fmt.Errorf("unknown command %q\n\n%s", args[0], usage)
	}
}
