// Command agentarch-harness is the ENTRYPOINT of the coding runtime image.
//
// It reads the pod contract the platform injects, renders the harness's
// configuration, clones the workspace repository, runs the harness
// non-interactively, gates the result, scans the diff, commits, pushes one
// branch, opens a draft pull request, and prints machine-readable markers.
//
// The repository token stays in this process. The harness child environment is
// scrubbed of GIT_TOKEN and the claims JWT, so the harness can run local git
// commands but cannot authenticate a push.
package main

import (
	"context"
	"fmt"
	"os"
)

func main() {
	cfg, err := ConfigFromEnv(os.Getenv, os.Stdout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "coding harness: %v\n", err)
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.DefaultTimeout())
	defer cancel()

	result, err := Run(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "coding harness: %v\n", err)
		os.Exit(1)
	}
	if result.Summary != "" {
		fmt.Fprintf(os.Stdout, "%s%s\n", ResultPrefix, result.Summary)
	}
	fmt.Fprintf(os.Stdout, "%s%s\n", PullRequestPrefix, result.PullRequestURL)
	fmt.Fprintf(os.Stdout, "%s%s\n", BranchPrefix, result.Branch)
	fmt.Fprintf(os.Stdout, "%s%s\n", BaseCommitPrefix, result.BaseCommit)
}

// Markers the platform parses from the pod log. They are the only channel
// between the pod and the run record.
const (
	ResultPrefix      = "agentarch-run: result "
	PullRequestPrefix = "agentarch-run: pull-request "
	BranchPrefix      = "agentarch-run: branch "
	BaseCommitPrefix  = "agentarch-run: base-commit "
)
