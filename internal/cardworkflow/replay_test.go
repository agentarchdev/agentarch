package cardworkflow

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	temporallog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"
)

// A recorded history replays under this code, which is the risk every change to
// the card's branches carries: the card lives for days, and a worker restarted
// with the new code replays the history the old code recorded. Each fixture was
// recorded against the cluster's Temporal by the binary that ran the acceptance
// run it names, so these are the histories a rollout meets rather than ones this
// slice produced for the test:
//
//   - the two pre-slice histories were recorded by the merged code before this
//     slice (the child-card acceptance run),
//   - the gate history was recorded by this branch's previous head, and it is
//     the one with a human column: it parks, refuses and approves through the
//     gate, so a change to the gate's decisions breaks this replay before it
//     reaches a cluster.
func TestAPreSliceHistoryReplaysUnderThisCode(t *testing.T) {
	for _, name := range []string{
		"pre-slice-stub-history.json",
		"pre-slice-leader-history.json",
		"slice4-gate-history.json",
	} {
		t.Run(name, func(t *testing.T) {
			replayer := worker.NewWorkflowReplayer()
			replayer.RegisterWorkflow(CardWorkflow)
			err := replayer.ReplayWorkflowHistoryFromJSONFile(
				temporallog.NewStructuredLogger(slog.New(slog.NewTextHandler(io.Discard, nil))), filepath.Join("testdata", name))
			if err != nil {
				t.Fatalf("replay of %s: %v", name, err)
			}
		})
	}
}
