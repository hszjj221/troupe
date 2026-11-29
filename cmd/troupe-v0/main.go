package main

import (
	"fmt"
	"os"

	"github.com/hszjj221/troupe/internal/taskproc"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "__step-worker" {
		os.Exit(taskproc.Worker(os.Args[2]))
	}
	fmt.Fprintln(os.Stderr, "no task command specified")
	os.Exit(2)
}
