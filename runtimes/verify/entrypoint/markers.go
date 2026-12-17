package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"
)

// Marker framing and outcome markers shared with the platform parser. The
// nonce is generated after all child processes have exited, so unprivileged
// stdout in the same pod log cannot forge a pass, fail, or failure stage.
const (
	MarkerBeginPrefix = "agentarch-run: markers-begin "
	MarkerEndPrefix   = "agentarch-run: markers-end "
	OutcomePrefix     = "agentarch-run: outcome "
	// maxOutcomeReasonRunes bounds the reason carried in the outcome line.
	maxOutcomeReasonRunes = 400
)

// Stage names used in a verify failure outcome. A failing verification keeps
// its own structured pass/fail findings; setup errors name the stage that
// stopped the runner before it could verify.
const (
	StageConfig = "config"
	StageSetup  = "setup"
	StageVerify = "verify"
)

func markerNonce() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("%d-%d", time.Now().UnixNano(), time.Now().UnixNano())
}

// boundOutcomeReason collapses whitespace and bounds rune length so a marker
// line cannot carry a log flood.
func boundOutcomeReason(raw string) string {
	reason := strings.Join(strings.Fields(raw), " ")
	if utf8.RuneCountInString(reason) <= maxOutcomeReasonRunes {
		return reason
	}
	runes := []rune(reason)
	return string(runes[:maxOutcomeReasonRunes-3]) + "..."
}

// FormatFailureOutcome is the one-line outcome body for a failed run.
func FormatFailureOutcome(stage, reason string) string {
	return fmt.Sprintf("failed stage %s reason %s", stage, reason)
}

// writeFailureMarkers prints a fresh-nonce framed outcome marker for a failure
// that happened before a verification result existed.
func writeFailureMarkers(w io.Writer, stage, reason string) {
	nonce := markerNonce()
	fmt.Fprintf(w, "%s%s\n", MarkerBeginPrefix, nonce)
	fmt.Fprintf(w, "%s%s\n", OutcomePrefix, FormatFailureOutcome(stage, reason))
	fmt.Fprintf(w, "%s%s\n", MarkerEndPrefix, nonce)
}

// failureReason summarizes the findings into one bounded outcome reason.
func failureReason(findings Findings) string {
	if len(findings.Issues) == 0 {
		return "verification failed"
	}
	return boundOutcomeReason("verification failed: " + strings.Join(findings.Issues, "; "))
}
