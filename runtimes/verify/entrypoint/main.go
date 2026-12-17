package main

import (
	"context"
	"fmt"
	"os"
)

func main() {
	cfg, err := ConfigFromEnv(os.Getenv, os.Stdout)
	if err != nil {
		writeFailureMarkers(os.Stdout, StageConfig, boundOutcomeReason(err.Error()))
		fmt.Fprintf(os.Stderr, "verify runner: %v\n", err)
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.DefaultTimeout())
	defer cancel()

	result, runErr := Run(ctx, cfg)
	if runErr != nil {
		writeFailureMarkers(os.Stdout, StageSetup, boundOutcomeReason(runErr.Error()))
		fmt.Fprintf(os.Stderr, "verify runner: %v\n", runErr)
		os.Exit(1)
	}
	WriteMarkers(os.Stdout, result)
	if !result.Passed {
		os.Exit(1)
	}
}
