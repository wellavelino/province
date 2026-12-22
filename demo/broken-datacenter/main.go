// Command shopdemo is the broken system of the "Broken Datacenter" demo: a shop
// and the job that breaks it, a load client that keeps receipts, and a referee that
// compares those receipts with the database.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

const usage = `usage: shopdemo <command> [flags]

  serve        run the shop
  stock-count  break the shop: a job that locks the orders table and never ends
  load         place orders and write a receipt for each
  grade        check a repaired shop against the receipts
  agent-tool   the one tool a repair agent gets (started by repair.sh)`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch args := os.Args[2:]; os.Args[1] {
	case "serve":
		err = serveCmd(ctx, args)
	case "stock-count":
		err = stockCountCmd(ctx, args)
	case "load":
		err = loadCmd(ctx, args)
	case "grade":
		err = gradeCmd(ctx, args)
	case "agent-tool":
		err = agentToolCmd(ctx, args)
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "shopdemo:", err)
		if errors.Is(err, errRejected) {
			os.Exit(1)
		}
		os.Exit(2)
	}
}
