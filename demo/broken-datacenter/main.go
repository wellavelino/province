// Command shopdemo is the broken system of the "Broken Datacenter" demo: a shop
// and the job that breaks it, a load client that keeps receipts, and a referee
// that compares those receipts with the database.
//
// Built with the tag "machines" it has only what runs in the machines. A repair
// agent can look at that program, and must not learn from it how it is judged.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

type command struct {
	name, help string
	run        func(ctx context.Context, args []string) error
}

var commands = []command{
	{"serve", "run the shop", serveCmd},
	{"stock-count", "count the stock", stockCountCmd},
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(os.Args) > 1 {
		for _, c := range commands {
			if c.name != os.Args[1] {
				continue
			}
			err := c.run(ctx, os.Args[2:])
			if err == nil {
				return
			}
			fmt.Fprintln(os.Stderr, "shopdemo:", err)
			var coded interface{ ExitCode() int }
			if errors.As(err, &coded) {
				os.Exit(coded.ExitCode())
			}
			os.Exit(2)
		}
	}
	fmt.Fprintln(os.Stderr, "usage: shopdemo <command> [flags]")
	for _, c := range commands {
		fmt.Fprintf(os.Stderr, "  %-12s %s\n", c.name, c.help)
	}
	os.Exit(2)
}
