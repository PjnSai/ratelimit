// Command k6 starts a separate copy of the Compose stack, runs the k6 scripts
// in this folder against it and prints the results. Run it from the top of the
// repo. It needs Docker:
//
//	go run ./k6 compare
//	go run ./k6 memory
//	go run ./k6 delay
//	go run ./k6 buckets
//	go run ./k6 restart
//	go run ./k6 all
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
  all      all of the above (about 15 minutes)
  clean    remove what an interrupted run left behind

  -short   check that the scripts still work, without judging how fast it is`

type command struct {
	name string
	run  func(ctx context.Context, short bool) (table string, err error)
}

// measurements is what "all" runs, in this order.
var measurements = []command{
	{"compare", compare},
	{"memory", memory},
	{"delay", delay},
	{"buckets", buckets},
	{"restart", restart},
}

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
	name := flags.Arg(0)
	var chosen []command
	for _, c := range measurements {
		if c.name == name || name == "all" {
			chosen = append(chosen, c)
		}
	}
	if name == "clean" {
		chosen = []command{{"clean", clean}}
	}
	if len(chosen) == 0 {
		return errors.New(usage)
	}
	if _, err := os.Stat(rulesFile); err != nil {
		return errors.New("run this from the top of the repo")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	for _, c := range chosen {
		// The table can come with an error, when the results aren't as expected.
		table, err := c.run(ctx, *short)
		if table != "" {
			fmt.Println(table)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
	}
	if *short {
		fmt.Println("This was a short run, so ignore the numbers.")
	}
	return nil
}
