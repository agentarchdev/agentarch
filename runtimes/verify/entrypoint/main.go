package main

import (
	"context"
	"fmt"
	"os"
)

func main() {
	cfg, err := ConfigFromEnv(os.Getenv, os.Stdout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "verify runner: %v\n", err)
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.DefaultTimeout())
	defer cancel()

	result, runErr := Run(ctx, cfg)
	if result.HeadCommit != "" || runErr == nil {
		WriteMarkers(os.Stdout, result)
	}
	if runErr != nil {
		fmt.Fprintf(os.Stderr, "verify runner: %v\n", runErr)
		os.Exit(1)
	}
	if !result.Passed {
		os.Exit(1)
	}
}
