package cardworkflow

import (
	"errors"
	"testing"
	"time"

	"strings"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// withLegacyPatches makes a card take the branch it took before these patch ids
// existed. The test environment records the markers on a fresh execution, so a
// pre-slice history cannot be produced here; forcing the default is the same
// selector the replay would make.
func withLegacyPatches(t *testing.T) {
	t.Helper()
	previous := getVersion
	getVersion = func(_ workflow.Context, _ string, minSupported, _ workflow.Version) workflow.Version {
		return minSupported
	}
	t.Cleanup(func() { getVersion = previous })
}

// The one place the default is decided: an unmarked history keeps the pre-slice
// branch, and each id is independent so one change can land without the other.
func TestChildPatchesDefaultToThePreSliceBranch(t *testing.T) {
	legacy := childPatches(workflow.DefaultVersion, workflow.DefaultVersion)
	if legacy.childSettlement || legacy.childStart {
		t.Fatalf("childPatches(default) = %+v, want both branches pre-slice", legacy)
	}
	current := childPatches(1, 1)
	if !current.childSettlement || !current.childStart {
		t.Fatalf("childPatches(1, 1) = %+v, want both branches patched", current)
	}
	mixed := childPatches(1, workflow.DefaultVersion)
	if !mixed.childSettlement || mixed.childStart {
		t.Fatalf("childPatches(1, default) = %+v, want the settlement patch alone", mixed)
	}
}

// A card recorded before the patch keeps the settlement it was recorded with: a
// record with no window is held, and a record marked running with no run is left
// alone. Both are the behaviors the new branch changed.
func TestAPreSliceCardKeepsThePreSliceSettlement(t *testing.T) {
	withLegacyPatches(t)
	previous := childPollInterval
	childPollInterval = 10 * time.Minute
	t.Cleanup(func() { childPollInterval = previous })

	now := time.Now()
	unreadable := childrenInput(4, 1)
	state := newState(unreadable)
	state.Plan = &leaderturn.Plan{Tasks: []leaderturn.Task{{Key: "impl", Title: "Implement it", Role: "writer"}}}
	state.Children = []ChildRecord{
		{Key: "impl", Status: ChildRunning, RunID: "run-legacy", ReservedUSD: 0.1, ReservedAt: now.Add(-72 * time.Hour)},
		{Key: "audit", Status: ChildRunning, ReservedUSD: 0.1, ReservedAt: now.Add(-72 * time.Hour)},
	}
	unreadable.State = &state

	projection := &fakeRuns{err: errors.New("temporal: unavailable")}
	acts, _, _ := childActivities(t, newChildBoard(), projection, "")
	queried := runQueryCardUntil(t, unreadable, nil, acts, 40*time.Minute, 50*time.Minute)

	held := childByKey(queried, "impl")
	if held == nil || held.Released || held.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want the pre-slice hold: no window meant no reclaim", held)
	}
	if !strings.Contains(held.Note, "stays committed until a person settles it") {
		t.Fatalf("note = %q, want the pre-slice wording", held.Note)
	}
	noRun := childByKey(queried, "audit")
	if noRun == nil || noRun.Released || noRun.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want the pre-slice branch to leave a run-less record alone", noRun)
	}
}

// A workspace that runs half-hour work must not hold a reservation for the
// platform's day: the ceiling comes from its own policy, and the approval wait
// is part of it because the key includes that wait.
func TestTheHoldCeilingComesFromTheWorkspacePolicy(t *testing.T) {
	workspace := childrenInput(4, 1)
	workspace.MaxRunSeconds = 1800
	want := runs.KeyLifetimeWithApproval(
		runStartupAllowance,
		30*time.Minute,
		time.Duration(factory.MaxApprovalTimeoutSeconds)*time.Second,
	)
	if got := reclaimCeiling(workspace); got != want {
		t.Fatalf("reclaimCeiling() = %v, want %v (the workspace's own window plus the approval ceiling)", got, want)
	}
	// No workspace ceiling: the deployment's maximum is the fallback, and it is
	// larger than any workspace that declared one.
	fallback := childrenInput(4, 1)
	if reclaimCeiling(fallback) <= reclaimCeiling(workspace) {
		t.Fatalf("fallback ceiling = %v, want it larger than the workspace's %v",
			reclaimCeiling(fallback), reclaimCeiling(workspace))
	}
}

// A started child's deadline is the run's key lifespan, which carries the
// approval wait. A reclaim computed from the execution window alone would fire
// while the run is still waiting for approval and could still spend.
func TestAChildDeadlineCoversItsApprovalWait(t *testing.T) {
	card := newChildBoard()
	projection := &fakeRuns{}
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, projection, decision)
	lifespan := 2 * time.Hour
	creator.lifespan = lifespan

	in := childrenInput(4, 1)
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		10*time.Second, 15*time.Second)

	child := childByKey(queried, "impl")
	if child == nil || child.Status != ChildRunning {
		t.Fatalf("child = %+v, want it running", child)
	}
	started := child.UpdatedAt
	if child.Deadline.Before(started.Add(lifespan - time.Minute)) {
		t.Fatalf("deadline = %v, want the run's %v lifespan counted from the start", child.Deadline, lifespan)
	}
	if !strings.Contains(child.Note, "held until") {
		t.Fatalf("note = %q, want the hold and its horizon named for a person", child.Note)
	}
}

// An unknown start holds the reservation while the card retries: releasing on
// the first poll could hand a live run's money to the next child.
func TestAnUnknownStartHoldsItsReservation(t *testing.T) {
	// One start is five activity attempts under the card's retry policy, so
	// the first answer arrives about fifteen seconds in. The poll is pushed out
	// past that so the query sees the hold, not the next attempt.
	previous := childPollInterval
	childPollInterval = 30 * time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, &fakeRuns{}, decision)
	creator.fail = 1_000

	in := childrenInput(4, 1)
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		20*time.Second, 25*time.Second)

	child := childByKey(queried, "impl")
	if child == nil {
		t.Fatal("the child record was dropped")
	}
	if child.Released || child.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want the reservation held while the start is unknown", child)
	}
	if child.Status != ChildWaiting {
		t.Fatalf("status = %q, want it waiting for a retry", child.Status)
	}
	if !strings.Contains(child.Note, "held while the card retries") {
		t.Fatalf("note = %q, want it to say the reservation is held", child.Note)
	}
}

// Past the attempt cap an unknown start stops: the child is blocked, the
// reservation is released, and the note says a run may still exist.
func TestAnUnknownStartBlocksReleasedAtTheCap(t *testing.T) {
	previous := childPollInterval
	childPollInterval = time.Second
	t.Cleanup(func() { childPollInterval = previous })

	card := newChildBoard()
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, &fakeRuns{}, decision)
	creator.fail = 1_000

	in := childrenInput(4, 1)
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		100*time.Second, 110*time.Second)

	child := childByKey(queried, "impl")
	if child == nil || child.Status != ChildBlocked {
		t.Fatalf("child = %+v, want it blocked after the attempts ran out", child)
	}
	if !child.Released || child.ReservedUSD != 0 || child.SpentUSD != 0 {
		t.Fatalf("child = %+v, want the reservation released and nothing charged", child)
	}
	if !strings.Contains(child.Note, "a run may exist") {
		t.Fatalf("note = %q, want it to warn that a run may exist", child.Note)
	}
}

// approvalCard is a card whose one child is running under a key minted for a
// lifespan that includes the approval wait.
func approvalCard(t *testing.T, lifespan time.Duration) (Input, *fakeRuns) {
	t.Helper()
	now := time.Now()
	in := childrenInput(4, 1)
	state := newState(in)
	state.Plan = &leaderturn.Plan{Tasks: []leaderturn.Task{{Key: "impl", Title: "Implement it", Role: "writer"}}}
	state.Children = []ChildRecord{{
		Key:         "impl",
		Status:      ChildRunning,
		RunID:       "run-impl",
		ReservedUSD: 0.1,
		ReservedAt:  now.Add(-5 * time.Minute),
		Deadline:    now.Add(lifespan),
	}}
	in.State = &state
	projection := &fakeRuns{}
	projection.set("run-impl", runs.StatusWaitingForApproval)
	return in, projection
}

// While a run sits in approval the card holds its reservation, and the note a
// person reads names the wait and the moment the hold ends — which is the key's
// expiry, past the approval window, so no reclaim can fire while an approval is
// still possible.
func TestAWaitingRunHoldsItsReservationAndNamesTheApproval(t *testing.T) {
	in, projection := approvalCard(t, 90*time.Minute)
	acts, _, _ := childActivities(t, newChildBoard(), projection, "")
	queried := runQueryCardUntil(t, in, nil, acts, 10*time.Minute, 15*time.Minute)

	child := childByKey(queried, "impl")
	if child == nil {
		t.Fatal("the child record was dropped")
	}
	if child.Released || child.ReservedUSD != 0.1 || child.SpentUSD != 0 {
		t.Fatalf("child = %+v, want the reservation held while the gate can still answer", child)
	}
	if !strings.Contains(child.Note, "waiting for an approval") {
		t.Fatalf("note = %q, want it to name the approval wait", child.Note)
	}
	if !strings.Contains(child.Note, "without a spend") {
		t.Fatalf("note = %q, want it to say a timed-out wait ends without a spend", child.Note)
	}
}

// When the approval window and the run's own window have both expired the wait
// ends the run, and because a run is approved before its pod exists the
// reservation goes back rather than being reclaimed.
func TestALapsedApprovalReleasesItsReservation(t *testing.T) {
	// Polls are pushed out so a long virtual wait does not trip the card's
	// continue-as-new trigger, which is about events, not time.
	previous := childPollInterval
	childPollInterval = 20 * time.Minute
	t.Cleanup(func() { childPollInterval = previous })

	in, projection := approvalCard(t, 60*time.Minute)
	acts, _, _ := childActivities(t, newChildBoard(), projection, "")
	queried := runQueryCardUntil(t, in, nil, acts, 85*time.Minute, 90*time.Minute)

	child := childByKey(queried, "impl")
	if child == nil || !child.Released || child.ReservedUSD != 0 {
		t.Fatalf("child = %+v, want the reservation released once the wait has lapsed", child)
	}
	if child.SpentUSD != 0 {
		t.Fatalf("spent = %v, want nothing charged: the run never reached a pod", child.SpentUSD)
	}
	if !strings.Contains(child.Note, "released") || !strings.Contains(child.Note, "nothing could have been spent") {
		t.Fatalf("note = %q, want it to say the money was released because nothing could have been spent", child.Note)
	}
}

// A card recorded before the patch holds its start failure as an application
// error payload, not as a classified outcome. A replay reaches that event with
// no activity to run, so the card must still read the payload it recorded and
// resolve the child the way it did the first time: running, with the run it was
// told about, its budget committed.
func TestAPreSliceCardReadsTheStartFailureItRecorded(t *testing.T) {
	withLegacyPatches(t)
	card := newChildBoard()
	decision := planJSON(t, leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1})
	acts, creator, _ := childActivities(t, card, &fakeRuns{}, decision)
	creator.err = temporal.NewApplicationErrorWithCause(
		"could not start the run workflow",
		StartFailureType,
		errors.New("temporal: namespace unavailable"),
		StartFailureDetails{MayExist: true, RunID: "run-old", Reason: "could not start the run workflow"},
	)

	in := childrenInput(4, 1)
	queried := runQueryCardUntil(t, in, []CardEvent{event("d1", "intake")}, acts,
		10*time.Second, 15*time.Second)

	child := childByKey(queried, "impl")
	if child == nil || child.Status != ChildRunning || child.RunID != "run-old" {
		t.Fatalf("child = %+v, want it running on the run the recorded failure named", child)
	}
	if child.Released || child.ReservedUSD != 0.1 {
		t.Fatalf("child = %+v, want its budget committed until that run is settled", child)
	}
	if child.Deadline.IsZero() {
		t.Fatal("deadline = zero, want the pre-patch ceiling so the record is not held forever")
	}
}
