package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/hszjj221/troupe/internal/taskcheck"
	"github.com/hszjj221/troupe/internal/taskcli"
	"github.com/hszjj221/troupe/internal/taskproc"
	"github.com/hszjj221/troupe/internal/taskservice"
)

func main() {
	args := os.Args[1:]
	if len(args) == 2 && args[0] == "__step-worker" {
		os.Exit(taskproc.Worker(args[1]))
	}
	if len(args) > 1 && args[0] == "__go-check" {
		os.Exit(taskcheck.Worker(args[1:]))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if len(args) == 2 && args[0] == "__daemon" {
		err := taskservice.Serve(ctx, taskservice.Options{StateRoot: args[1]})
		if err != nil && !errors.Is(err, taskservice.ErrDaemonRunning) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(taskcli.Execute(ctx, args, os.Stdout, os.Stderr))
}
