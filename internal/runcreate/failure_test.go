package runcreate

import (
	"errors"
	"testing"
)

// A caller holding budget needs to know what a failed create left behind. A
// refusal happens before anything is minted, so the reservation may go back; a
// store or workflow failure may have left a run, so the caller must settle it.
func TestMayHaveCreatedTellsRefusalsFromFailures(t *testing.T) {
	for _, outcome := range []string{"invalid", "policy_rejected", "coding_busy", "conflict"} {
		may, runID := MayHaveCreated(&Failure{Status: 422, Outcome: outcome, RunID: "run-1"})
		if may || runID != "" {
			t.Fatalf("%s: may = %v, run = %q, want a refusal with nothing to settle", outcome, may, runID)
		}
	}
	for _, outcome := range []string{"error", "start_failed"} {
		may, runID := MayHaveCreated(&Failure{Status: 500, Outcome: outcome, RunID: "run-1"})
		if !may || runID != "run-1" {
			t.Fatalf("%s: may = %v, run = %q, want the run to settle", outcome, may, runID)
		}
	}
	if may, runID := MayHaveCreated(errors.New("the worker went away")); may || runID != "" {
		t.Fatalf("unclassified: may = %v, run = %q, want no claim that a run exists", may, runID)
	}
}
