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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

const maxOutcomeReasonRunes = 400

func main() {
	cfg, err := ConfigFromEnv(os.Getenv, os.Stdout)
	if err != nil {
		writeFailureMarkers(os.Stdout, StageConfig, boundOutcomeReason(err.Error()), nil)
		fmt.Fprintf(os.Stderr, "coding harness: %v\n", err)
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.DefaultTimeout())
	defer cancel()

	result, err := Run(ctx, cfg)
	if err != nil {
		stage, reason := outcomeForError(err)
		writeFailureMarkers(os.Stdout, stage, reason, collectReportFiles(cfg.ReportDir))
		fmt.Fprintf(os.Stderr, "coding harness: %v\n", err)
		os.Exit(1)
	}
	writeResultMarkers(os.Stdout, result)
}

// outcomeForError extracts the staged failure the marker names. An untyped
// error still gets a bounded reason and the generic wrapper stage.
func outcomeForError(err error) (stage, reason string) {
	stage = "wrapper"
	var staged *StageError
	if errors.As(err, &staged) && staged.Stage != "" {
		stage = staged.Stage
	}
	return stage, boundOutcomeReason(err.Error())
}

// boundOutcomeReason collapses whitespace to one line and bounds the rune
// count so a marker line stays readable and cannot carry a pod log flood.
func boundOutcomeReason(raw string) string {
	reason := strings.Join(strings.Fields(raw), " ")
	if utf8.RuneCountInString(reason) <= maxOutcomeReasonRunes {
		return reason
	}
	runes := []rune(reason)
	return string(runes[:maxOutcomeReasonRunes-3]) + "..."
}

// writeFailureMarkers prints a fresh-nonce framed outcome marker for a failed
// run. The nonce is generated after the child processes have exited, so
// harness stdout in the same pod log cannot forge a failure stage or reason.
func writeFailureMarkers(w io.Writer, stage, reason string, report *Report) {
	nonce := markerNonce()
	fmt.Fprintf(w, "%s%s\n", MarkerBeginPrefix, nonce)
	fmt.Fprintf(w, "%s%s\n", OutcomePrefix, FormatFailureOutcome(stage, reason))
	writeReportMarker(w, report)
	fmt.Fprintf(w, "%s%s\n", MarkerEndPrefix, nonce)
}

// writeReportMarker prints the report as one base64-encoded JSON marker line.
func writeReportMarker(w io.Writer, report *Report) {
	if encoded := encodeReportMarker(report); encoded != "" {
		fmt.Fprintf(w, "%s%s\n", ReportPrefix, encoded)
	}
}

// FormatFailureOutcome is the one-line outcome body shared with tests.
func FormatFailureOutcome(stage, reason string) string {
	return fmt.Sprintf("failed stage %s reason %s", stage, reason)
}

// writeResultMarkers prints the machine-readable lines the platform parses
// from the pod log. The lessons marker is present only when the wrapper
// rendered a lessons section. The wrapper frames every marker block with a
// fresh random nonce generated after the harness and gate have exited, so
// harness stdout sharing the same pod log cannot forge a result or a no-change
// stop: the platform reads only the last complete frame.
func writeResultMarkers(w io.Writer, result Result) {
	nonce := markerNonce()
	fmt.Fprintf(w, "%s%s\n", MarkerBeginPrefix, nonce)
	fmt.Fprintf(w, "%s%s\n", OutcomePrefix, "succeeded")
	if result.Summary != "" {
		fmt.Fprintf(w, "%s%s\n", ResultPrefix, result.Summary)
	}
	if result.Stopped != "" {
		fmt.Fprintf(w, "%s%s\n", StoppedPrefix, result.Stopped)
	}
	if result.PullRequestURL != "" {
		fmt.Fprintf(w, "%s%s\n", PullRequestPrefix, result.PullRequestURL)
	}
	fmt.Fprintf(w, "%s%s\n", BranchPrefix, result.Branch)
	fmt.Fprintf(w, "%s%s\n", BaseCommitPrefix, result.BaseCommit)
	if result.HeadCommit != "" {
		fmt.Fprintf(w, "%s%s\n", HeadCommitPrefix, result.HeadCommit)
	}
	if len(result.Lessons) > 0 {
		fmt.Fprintf(w, "%s%s\n", LessonsPrefix, strings.Join(result.Lessons, ","))
	}
	writeReportMarker(w, result.Report)
	fmt.Fprintf(w, "%s%s\n", MarkerEndPrefix, nonce)
}

func markerNonce() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("%d-%d", time.Now().UnixNano(), os.Getpid())
}

// Markers the platform parses from the pod log. They are the only channel
// between the pod and the run record.
const (
	MarkerBeginPrefix = "agentarch-run: markers-begin "
	MarkerEndPrefix   = "agentarch-run: markers-end "
	OutcomePrefix     = "agentarch-run: outcome "
	ResultPrefix      = "agentarch-run: result "
	PullRequestPrefix = "agentarch-run: pull-request "
	BranchPrefix      = "agentarch-run: branch "
	BaseCommitPrefix  = "agentarch-run: base-commit "
	HeadCommitPrefix  = "agentarch-run: head-commit "
	LessonsPrefix     = "agentarch-run: lessons "
	StoppedPrefix     = "agentarch-run: stopped "
	ReportPrefix      = "agentarch-run: report "
)
