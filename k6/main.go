// Command k6 starts a separate copy of the Compose stack, runs the k6 scripts
// in this folder against it and prints the results. Run it from the top of the
// repo. It needs Docker:
//
//	go run ./k6 compare
//	go run ./k6 memory
//	go run ./k6 delay
//	go run ./k6 buckets
//	go run ./k6 restart
//
// The copy has its own project name, networks and secrets and no open ports,
// so the normal stack is never touched. If a run is cut off before it can tidy
// up, the next one does it, or:
//
//	go run ./k6 clean
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

const usage = `usage: go run ./k6 [-short] <command>

  compare  how much each algorithm lets through around a window edge
  memory   how much Redis memory each algorithm uses per client
  delay    how much time the limiter adds to a request (about 8 minutes)
  buckets  what goes wrong when each limiter has its own Redis
  restart  whether requests fail while limiters are replaced, or when one crashes
  clean    remove what an interrupted run left behind

  -short   run for a few seconds to check the scripts still work`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("k6", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	short := flags.Bool("short", false, "")
	if err := flags.Parse(args); err != nil || flags.NArg() != 1 {
		return errors.New(usage)
	}
	var command func(ctx context.Context, short bool) (table string, err error)
	switch flags.Arg(0) {
	case "compare":
		command = compare
	case "memory":
		command = memory
	case "delay":
		command = delay
	case "buckets":
		command = buckets
	case "restart":
		command = restart
	case "clean":
		command = clean
	default:
		return errors.New(usage)
	}
	if _, err := os.Stat(rulesFile); err != nil {
		return errors.New("run this from the top of the repo")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The table can come with an error, when the results aren't as expected.
	table, err := command(ctx, *short)
	fmt.Print(table)
	return err
}
