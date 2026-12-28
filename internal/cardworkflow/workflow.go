package cardworkflow

import (
	"fmt"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/delivery"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// Activity timeouts. Each activity is a single request with its own retry
// policy, so a board or gateway outage fails that step instead of the card.
const (
	activityTimeout = time.Minute
	activityRetries = 5
)

// A card lives for days and a ContinueAsNew replays through whatever worker is
// running, so a change in behavior is gated: a history recorded before the
// change takes the branch it took the first time.
const (
	// patchChildSettlement gates the charge-on-finish settlement and the start
	// that reads the platform's facts instead of an error's type.
	patchChildSettlement = "slice-3-child-settlement"
	// patchGate gates parking at a human stage and judging the move out of it.
	patchGate = "slice-4-gate"
	// patchGateDelivery is the version question a card recorded before the gate
	// existed asks for each of its deliveries, and its change id carries the
	// delivery id. See gatedDelivery.
	patchGateDelivery = "slice-4-gate-delivery:"
	// patchRework gates the attempt keys and the failure-or-rejection rework.
	patchRework = "slice-4-rework"
	// patchClaim gates the durable card claim fence and its lease lifecycle.
	patchClaim = "slice-5-card-claim"
	// patchIntakeCommand is the version question a delivery recorded before
	// command facts existed asks for, with the delivery id in the change id.
	// See intakeCommandPatched.
	patchIntakeCommand = "slice-5-intake-command:"
	// patchPRFeedback gates the non-column pull-request feedback event.
	patchPRFeedback = "slice-6-pr-feedback:"
	// patchStartComment gates the card notice posted when a stage starts a
	// run, so older card histories replay without that extra activity.
	patchStartComment = "slice-start-comment"
	// patchGateEvidence gates review-gate evidence collection and its park
	// comment block, so older histories keep their recorded comment body.
	patchGateEvidence = "review-gate-evidence"
	// patchLeaderSpend gates recording each leader turn's priced spend in the
	// decision ledger.
	patchLeaderSpend = "leader-spend-accounting"
	// patchGateRouting gates advisory reviewer assignment, the gate_parked
	// decision, and the optional second escalation reminder.
	patchGateRouting = "gate-reviewer-routing"
	// patchGateTimerClaim gates reacquiring the lease for gate timer comments.
	patchGateTimerClaim = "gate-timer-claim"
	// patchSpecialist gates advisory specialist workflow triggers and result
	// events, and patchSpecialistTrigger/Result carry per-delivery answers for
	// pre-patch histories.
	patchSpecialist        = "specialist-workflows"
	patchSpecialistTrigger = "specialist-trigger:"
	patchSpecialistResult  = "specialist-result:"
)

// The gate is gated like the others, and the reason is a recorded history: the
// pre-slice workflow already accepted `action: human` and answered a delivery
// into such a column by recording the stage and starting nothing. The gate
// answers the same delivery with a park and a comment, and a comment is a
// command the old history does not have, so replaying that history under an
// ungated gate fails the way it should - the card wedges.
//
// A card recorded before the slice therefore takes the branch its history
// recorded for every delivery already in it, and is gated on every delivery
// that arrives now: see gatedDelivery. A card created after the slice carries
// the answer in its state (state.GatePatch); the bit is written on the first
// execution and carried across every handoff, where a fresh and empty history
// cannot diverge.

// getVersion is workflow.GetVersion. It is a variable so a test can drive the
// branch a pre-slice history takes: the test environment records the markers on
// a fresh execution, so it cannot produce a history that predates them.
var getVersion = workflow.GetVersion

// cardPatches says which behavior this card was recorded with. Every answer is
// taken once, on the execution the card started with, and carried in the state:
// a ContinueAsNew has an empty history, so GetVersion there would answer for the
// fresh execution rather than for the card.
type cardPatches struct {
	childSettlement bool
	gate            bool
	rework          bool
	claim           bool
	prFeedback      bool
	startComment    bool
	gateEvidence    bool
	leaderSpend     bool
	gateRouting     bool
	timerClaim      bool
	specialist      bool
}

// askVersion takes one version answer and records it as a bit in the state.
func askVersion(ctx workflow.Context, id string) int {
	if getVersion(ctx, id, workflow.DefaultVersion, 1) >= 1 {
		return 1
	}
	return 0
}

// storedPatches reads the answers this card carries. Zero - the field absent -
// is a history recorded before that change, which takes the pre-slice branch.
func storedPatches(state *CardState) cardPatches {
	return cardPatches{
		childSettlement: settlementPatched(state),
		gate:            state.GatePatch == 1,
		rework:          state.ReworkPatch == 1,
		claim:           state.ClaimPatch == 1,
		prFeedback:      state.PRFeedbackPatch == 1,
		startComment:    state.StartCommentPatch == 1,
		gateEvidence:    state.GateEvidencePatch == 1,
		leaderSpend:     state.LeaderSpendPatch == 1,
		gateRouting:     state.GateRoutingPatch == 1,
		timerClaim:      state.GateTimerClaimPatch == 1,
		specialist:      state.SpecialistPatch == 1,
	}
}

// gatedDelivery reports whether the gate judges one delivery.
//
// A card created after the gate carries its answer (patches.gate). A card
// recorded before it asks a version question per delivery, with the delivery id
// in the change id:
//
//   - A delivery already in the card's history was answered by the old code,
//     and during replay GetVersion answers DefaultVersion, so it keeps the
//     branch that history recorded. No comment is posted the history cannot
//     match.
//   - A delivery that arrives now is new work: GetVersion records the marker
//     for this delivery, and the gate judges it - a move out of a human column
//     is checked against that column's approvers, and a move into one parks the
//     card and names them. Every later replay finds the marker and judges it
//     the same.
//
// The change id carries the delivery id because GetVersion remembers one answer
// per change id for the whole workflow task: with a single id, a history that
// replays one old move out of a human column would answer every later delivery
// in that task with the old branch too.
func gatedDelivery(ctx workflow.Context, state CardState, in Input, event CardEvent, patches cardPatches) bool {
	if patches.gate {
		return true
	}
	if !gateReaches(state, in, event) {
		return false
	}
	return askVersion(ctx, patchGateDelivery+event.DeliveryID) >= 1
}

// intakeCommandPatched reports whether this delivery records command facts.
//
// Command facts were added to the claim-patched delivery record after v0.3.0.
// The intake record and the intake_resolved outcome are commands in the card's
// history, so the branch is gated per delivery, like gatedDelivery: a delivery
// already in a recorded history answers DefaultVersion during replay and keeps
// the record that history holds, while a delivery that arrives now records the
// marker and carries its facts on every later replay.
func intakeCommandPatched(ctx workflow.Context, event CardEvent) bool {
	return askVersion(ctx, patchIntakeCommand+event.DeliveryID) >= 1
}

// prFeedbackPatched gates the pull-request feedback path. A fresh card carries
// the answer in state; a pre-patch execution receiving its first feedback
// delivery records the marker per delivery, and replay of that history finds
// the same answer.
func prFeedbackPatched(ctx workflow.Context, event CardEvent, patches cardPatches) bool {
	if patches.prFeedback {
		return true
	}
	return askVersion(ctx, patchPRFeedback+event.DeliveryID) >= 1
}

// settlementPatched reports whether this card uses the charge-on-finish
// settlement.
//
// The decision is taken once, on the execution a card starts with, and carried
// in the state. A ContinueAsNew has an empty history, so GetVersion there would
// answer for the fresh execution rather than for the card; asking it again is
// what let a pre-slice card switch rules mid-life. A state without the field is
// a card recorded before the change, which means the pre-slice settlement.
func settlementPatched(state *CardState) bool {
	return state.ChildSettlement == 1
}

// cardRetryPolicy is the retry policy every card activity runs under.
func cardRetryPolicy() *temporal.RetryPolicy {
	return &temporal.RetryPolicy{
		InitialInterval:    time.Second,
		BackoffCoefficient: 2,
		MaximumAttempts:    activityRetries,
	}
}

// CardWorkflow owns one card. It receives typed events, decides what the
// target column means, and starts at most one run per stage. The claim is the
// workflow id, so the same card never has two live executions.
func CardWorkflow(ctx workflow.Context, in Input) error {
	state := newState(in)
	// A card the starter began is the only execution that asks the version
	// question; every handoff carries the answers in the state it passes on.
	if in.State == nil {
		state.ChildSettlement = askVersion(ctx, patchChildSettlement)
		state.GatePatch = askVersion(ctx, patchGate)
		state.ReworkPatch = askVersion(ctx, patchRework)
		state.ClaimPatch = askVersion(ctx, patchClaim)
		state.PRFeedbackPatch = askVersion(ctx, patchPRFeedback)
		state.StartCommentPatch = askVersion(ctx, patchStartComment)
		state.GateEvidencePatch = askVersion(ctx, patchGateEvidence)
		state.LeaderSpendPatch = askVersion(ctx, patchLeaderSpend)
		state.GateRoutingPatch = askVersion(ctx, patchGateRouting)
		state.GateTimerClaimPatch = askVersion(ctx, patchGateTimerClaim)
		state.SpecialistPatch = askVersion(ctx, patchSpecialist)
	}
	patches := storedPatches(&state)
	if err := workflow.SetQueryHandler(ctx, QueryCard, func() (CardState, error) {
		return state, nil
	}); err != nil {
		return err
	}

	events := workflow.GetSignalChannel(ctx, SignalCardEvent)
	// childrenTimer is the poll timer a card with a live child arms. It is the
	// status timer and the retry timer in one: nothing else wakes a card whose
	// children are still running.
	var childrenTimer workflow.Future
	// gateTimer is the first reminder a parked card arms, and escalationTimer
	// is the optional second. Neither advances the card: a gate waits for a
	// person, and a timeout is not one.
	var gateTimer workflow.Future
	var escalationTimer workflow.Future
	var claimTimer workflow.Future
	for {
		// Arm the poll from the state, not from the event that created it: a
		// handoff starts a new execution with live children and no new board
		// event, so the timer has to be re-armed on entry or the card would
		// never settle them.
		if childrenTimer == nil && childrenLive(state) {
			childrenTimer = workflow.NewTimer(ctx, childPollInterval)
		}
		// reminderDue needs a park record, and no history recorded before the
		// gate existed has one, so a gated card and a pre-slice card parked by a
		// new delivery both remind once and nothing else arms a timer.
		if gateTimer == nil && reminderDue(state, in) {
			gateTimer = workflow.NewTimer(ctx, reminderWait(ctx, state, in))
		}
		if escalationTimer == nil && patches.gateRouting && escalationDue(state, in) {
			escalationTimer = workflow.NewTimer(ctx, escalationWait(ctx, state, in))
		}
		// The lease renews while this execution holds it. A card at rest
		// releases it before arming another timer, so a parked card is not
		// kept claimed by a timer.
		if patches.claim && claimTimer == nil && state.Lease != nil && !state.Lease.ExpiresAt.IsZero() {
			claimTimer = workflow.NewTimer(ctx, claimRenewWait(ctx, &state))
		}
		// A selector on the workflow's own cancellation lets the card retire
		// cleanly instead of being killed mid-activity when an operator
		// cancels it.
		selector := workflow.NewSelector(ctx)
		var event CardEvent
		received := false
		selector.AddReceive(events, func(channel workflow.ReceiveChannel, _ bool) {
			channel.Receive(ctx, &event)
			received = true
		})
		selector.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {})
		ticked := false
		if childrenTimer != nil {
			selector.AddFuture(childrenTimer, func(workflow.Future) { ticked = true })
		}
		reminded := false
		if gateTimer != nil {
			selector.AddFuture(gateTimer, func(workflow.Future) { reminded = true })
		}
		escalated := false
		if escalationTimer != nil {
			selector.AddFuture(escalationTimer, func(workflow.Future) { escalated = true })
		}
		renewed := false
		if claimTimer != nil {
			selector.AddFuture(claimTimer, func(workflow.Future) { renewed = true })
		}
		selector.Select(ctx)
		if ctx.Err() != nil {
			if patches.claim {
				_ = releaseClaim(ctx, &state, in, true)
			}
			return nil
		}
		childrenTimer = nil
		gateTimer = nil
		escalationTimer = nil
		claimTimer = nil
		if renewed {
			state.Events++
			if patches.claim {
				released, err := releaseAtRest(ctx, &state, in)
				if err != nil {
					return err
				}
				if released {
					if state.Events >= ContinueAsNewTrigger {
						return continueAsNew(ctx, in, state)
					}
					continue
				}
			}
			if err := renewClaimLease(ctx, &state, in); err != nil {
				return err
			}
			if state.Lease == nil {
				if ok, err := ensureClaimLease(ctx, &state, in, CardEvent{}); err != nil {
					return err
				} else if !ok {
					return nil
				}
			}
			if state.Events >= ContinueAsNewTrigger {
				return continueAsNew(ctx, in, state)
			}
			continue
		}
		if reminded {
			// The reminder is a history step like an event, so a card parked
			// for a long time still hands off instead of growing forever.
			state.Events++
			if patches.timerClaim {
				if ok, err := ensureGateTimerClaim(ctx, &state, in); err != nil || !ok {
					if err != nil {
						return err
					}
					return nil
				}
			}
			if err := remindGate(ctx, &state, in, patches.gateRouting); err != nil {
				return err
			}
			if patches.timerClaim {
				if _, err := releaseAtRest(ctx, &state, in); err != nil {
					return err
				}
			}
			if state.Events >= ContinueAsNewTrigger {
				return continueAsNew(ctx, in, state)
			}
			continue
		}
		if escalated {
			state.Events++
			if patches.timerClaim {
				if ok, err := ensureGateTimerClaim(ctx, &state, in); err != nil || !ok {
					if err != nil {
						return err
					}
					return nil
				}
			}
			if err := escalateGate(ctx, &state, in); err != nil {
				return err
			}
			if patches.timerClaim {
				if _, err := releaseAtRest(ctx, &state, in); err != nil {
					return err
				}
			}
			if state.Events >= ContinueAsNewTrigger {
				return continueAsNew(ctx, in, state)
			}
			continue
		}
		if ticked {
			// A tick is a history step like an event: it counts against the
			// handoff trigger so a card with a long-running child still hands
			// off instead of growing one execution forever.
			state.Events++
			if err := childrenStage(ctx, &state, in, patches.childSettlement); err != nil {
				return err
			}
			if patches.claim {
				if _, err := releaseAtRest(ctx, &state, in); err != nil {
					return err
				}
			}
			if state.Events >= ContinueAsNewTrigger {
				return continueAsNew(ctx, in, state)
			}
			// The loop arms the next tick from the state, so a child that is
			// still live or still waiting keeps polling.
			continue
		}
		if !received {
			continue
		}
		if err := apply(ctx, &state, in, event, patches); err != nil {
			return err
		}
		if patches.claim {
			if _, err := releaseAtRest(ctx, &state, in); err != nil {
				return err
			}
		}
		if state.Events >= ContinueAsNewTrigger {
			return continueAsNew(ctx, in, state)
		}
	}
}

// ensureGateTimerClaim reacquires the card lease before a reminder or
// escalation comment. A parked card releases its lease at rest, so the fenced
// comment needs a fresh lease rather than the -1 unleased sentinel.
func ensureGateTimerClaim(ctx workflow.Context, state *CardState, in Input) (bool, error) {
	if state.ClaimPatch != 1 || claimLeaseValid(state, workflow.Now(ctx)) {
		return true, nil
	}
	return ensureClaimLease(ctx, state, in, CardEvent{Principal: principal.System("card-workflow")})
}

// apply handles one event. A duplicate and a stage already started are both
// no-ops; the two guards fail in opposite directions, so both are checked.
func apply(ctx workflow.Context, state *CardState, in Input, event CardEvent, patches cardPatches) error {
	if event.DeliveryID == "" {
		return nil
	}
	if seen(*state, event.DeliveryID) {
		return nil
	}

	// The claim comes before the durable delivery record or any board or run
	// action. A held claim leaves the event pending and retries on a timer.
	if patches.claim {
		acquired, err := ensureClaimLease(ctx, state, in, event)
		if err != nil || !acquired {
			return err
		}
	}

	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy:         cardRetryPolicy(),
	})

	// A reconciler event is the missed board delivery for a terminal stage
	// run. Convert it to the column move before the intake record so the
	// durable record and the normal stage machine see the same facts.
	if event.Kind == EventReconcile {
		normalizeReconcileEvent(*state, in, &event)
	}

	// The principal is pinned with the first accepted delivery and carried
	// across every handoff, so a later member directory publish cannot rewrite
	// who acted.
	pinnedPrincipal := eventPrincipal(state, in, event)
	if state.RequestedBy.IsZero() {
		state.RequestedBy = pinnedPrincipal
	}

	// The durable record is the second guard: it answers a redelivery that
	// arrives after this workflow has closed and forgotten the id. A
	// claim-patched card writes the full intake record once; a pre-claim
	// history keeps its recorded activity call so replay matches.
	var first bool
	var command *delivery.CommandFacts
	if patches.claim {
		if intakeCommandPatched(ctx, event) {
			command = commandFactsForEvent(event)
		}
		intake := intakeForEvent(in, event, pinnedPrincipal, workflow.Now(ctx))
		intake.Command = command
		var err error
		err = workflow.ExecuteActivity(actx, (*Activities).RecordIntake, RecordIntakeRequest{
			Intake: intake,
		}).Get(actx, &first)
		if err != nil {
			return err
		}
	} else {
		if err := workflow.ExecuteActivity(actx, (*Activities).RecordDelivery, event.DeliveryID).Get(actx, &first); err != nil {
			return err
		}
	}
	remember(state, event.DeliveryID)
	if !first {
		return nil
	}
	if patches.claim {
		outcome := map[string]any{
			"from":      event.From,
			"to":        event.To,
			"principal": pinnedPrincipal,
		}
		if command != nil {
			outcome["command"] = command
		}
		intake := RecordDecisionRequest{
			ID:               "intake:" + event.DeliveryID,
			Kind:             "intake_resolved",
			OccurredAt:       workflow.Now(ctx),
			Outcome:          outcome,
			Why:              "delivery accepted for the card",
			SourceDeliveryID: event.DeliveryID,
		}
		applyPrincipal(&intake, pinnedPrincipal)
		if err := recordCardDecision(ctx, state, in, intake); err != nil {
			return err
		}
	}

	// Signed issue-comment commands are handled after delivery dedupe and
	// claim acquisition and before column or gate handling. They never move
	// the card or change Gate.
	if event.Kind == EventIssueComment {
		state.Events++
		return handleIssueComment(ctx, state, in, event, patches)
	}

	// Verified pull-request feedback is handled after delivery dedupe and
	// claim acquisition and before column or gate handling. It never changes
	// Stage, Gate, Approvals or the human rework Attempt.
	if event.Kind == EventPRFeedback {
		state.Events++
		if !prFeedbackPatched(ctx, event, patches) {
			return nil
		}
		return handlePRFeedback(ctx, state, in, event)
	}
	if event.Kind == EventPRMerged {
		state.Events++
		return handlePRMerged(ctx, state, in, event)
	}
	if event.Kind == EventSpecialistResult {
		state.Events++
		if !specialistResultPatched(ctx, event, patches) {
			return nil
		}
		return handleSpecialistResult(ctx, state, in, event, actx, patches)
	}
	if event.Kind == EventReconcile {
		// The reconciler facts no longer match the card (for example a normal
		// delivery already advanced it); record the duplicate-free no-op.
		state.Events++
		return nil
	}

	column := event.To
	if state.Failure != nil {
		if strings.EqualFold(strings.TrimSpace(column), strings.TrimSpace(state.Failure.Column)) {
			// The platform's own failure move coming back as a webhook is
			// already recorded; a person's move to a different stage clears
			// the failure so the card can be worked again.
			state.Events++
			return nil
		}
		state.Failure = nil
	}

	// A delivery that leaves a human stage is judged before anything else, and
	// so is one that arrives while the card is parked: a refusal has to answer
	// even when the target column has no stage, and an approval has to be
	// recorded before the run it unlocks begins. The gate decides whether it
	// applies from the card's own stage, not from a park record, so a park a
	// dropped delivery never posted is still a gate.
	//
	// A card recorded before the gate existed takes its old branch for the
	// deliveries its history already holds - the stage recorded, nothing
	// started, nothing said - because that history has no comment in it and a
	// comment would wedge the replay. A delivery that arrives now is judged
	// (gatedDelivery), so such a card is gated from its next delivery, not from
	// its next execution.
	gated := gatedDelivery(ctx, *state, in, event, patches)
	var approvedBy string
	if gated {
		approval, handled, err := gateMove(ctx, state, in, event)
		if err != nil {
			return err
		}
		if handled {
			return nil
		}
		if approval != nil {
			approvedBy = approval.By
		}
	}

	policy, configured := in.Columns[column]
	if !configured {
		var ignored any
		claimID, token := claimFence(state)
		return workflow.ExecuteActivity(actx, (*Activities).CommentNoStage, UnconfiguredStageRequest{
			Card:         in.Card,
			Column:       column,
			ClaimID:      claimID,
			FencingToken: token,
		}).Get(actx, &ignored)
	}

	// A rework is a round of work the card already had: it bumps the attempt
	// before any key is read, so this round's run, turn and child markers do
	// not collide with the ones it replaces. At the cap the card records the
	// stop and starts nothing, because the run that asked for the rework has
	// already been paid for.
	verdict, trigger := verdictAdvance, ""
	if patches.rework {
		verdict, trigger = classify(*state, in, event)
	}
	if verdict == verdictNoop {
		return nil
	}
	if verdict == verdictRework {
		if state.ReworkStop != nil {
			return nil
		}
		stopped, err := reworkStage(ctx, state, in, event, trigger)
		if stopped || err != nil {
			state.Stage = column
			state.Events++
			return err
		}
	}

	// A stage decision is recorded even when it starts nothing, so the query
	// shows where the card is and the next event can be judged against it.
	state.Stage = column
	state.Events++
	// The card's first round of work is attempt 1, and it says so from the
	// moment it enters a stage: a reader comparing the card's attempt with its
	// run's should not have to know that a zero in the card means one.
	if state.Attempt < 1 {
		state.Attempt = 1
	}
	attempt := currentAttempt(*state)
	if state.SpecialistPending != nil &&
		(state.SpecialistPending.Column != column || state.SpecialistPending.Attempt != attempt) {
		state.SpecialistPending = nil
	}

	if specialistTriggersPatched(ctx, event, patches) {
		if err := startSpecialistTriggers(ctx, state, in, column, attempt, actx); err != nil {
			return err
		}
	}

	switch policy.Stage.Action {
	case factory.SquadActionHuman:
		if !gated {
			// A delivery already in a history recorded before the gate existed
			// recorded the stage and did nothing, and that history says so.
			// Parking would add a comment the replay cannot match.
			return nil
		}
		// A gate parks the card and says who can let it through. It starts
		// nothing itself: the person's move out is the approval, and the run
		// the move starts records them.
		return parkGate(ctx, state, in, column, event, patches.gateEvidence, patches.gateRouting)
	case factory.SquadActionLeader:
		// The leader stage is its own decision: one turn, validated before any
		// write. Human stages arrive in a later slice; none does nothing.
		if err := leaderStage(ctx, state, in, column, event); err != nil {
			return err
		}
		// A question parks the card instead of starting anything.
		if state.WaitingQuestion != "" {
			return nil
		}
		// A plan with no children is an intention nobody carries out. The
		// tasks become cards and runs here, bounded by the card's budget.
		return childrenStage(ctx, state, in, patches.childSettlement)
	case factory.SquadActionWorkflow:
		if err := startSpecialistStage(ctx, state, in, column, attempt, actx); err != nil {
			return err
		}
		return nil
	case factory.SquadActionAgent, factory.SquadActionVerify:
	default:
		return nil
	}
	if _, started := attemptValue(state.Runs, column, attempt); started {
		// One attempt starts one run per stage. A second event in the same
		// stage and attempt is a duplicate move, not a request for a second
		// run; a rework has its own attempt, so it really starts one.
		return nil
	}
	agent, ok := memberAgent(in.Squad, policy.Stage.Role)
	if !ok {
		// Validation refuses this at load time, so it is unreachable for a
		// published squad. Starting a run with an empty agent would spend a
		// key to learn the same thing.
		return nil
	}

	// Pin the board's option ids once, on the first event that will start
	// something. A move planned later reads the id, so a rename on the board
	// cannot retarget a card this workflow already decided about.
	if !pinned(*state, in) {
		var resolved map[string]string
		if err := workflow.ExecuteActivity(actx, (*Activities).PinColumns, PinColumnsRequest{
			Card:    in.Card,
			Columns: columns(in),
		}).Get(actx, &resolved); err != nil {
			return err
		}
		pin(state, resolved)
	}

	var started StartRunOutcome
	// The claim id is the card key the workflow was started with, which is
	// also its workflow id. Reading it from the state keeps it identical in a
	// test, where the execution id is the harness's own.
	claimID := state.ClaimID
	cardKey, fencingToken := claimFence(state)

	// A rework run reuses the card's open linked pull request when one exists
	// and carries the reviewer's reason or the previous failure findings into
	// the next attempt. A merged linked pull request fails the card instead.
	var reworkRun *ReworkContextResult
	if patches.rework && verdict == verdictRework && policy.Stage.Action == factory.SquadActionAgent {
		runIDs := make([]string, 0, len(state.Runs))
		seenRunIDs := map[string]bool{}
		for _, runID := range state.Runs {
			if runID != "" && !seenRunIDs[runID] {
				seenRunIDs[runID] = true
				runIDs = append(runIDs, runID)
			}
		}
		var resolved ReworkContextResult
		if err := workflow.ExecuteActivity(actx, (*Activities).ResolveReworkContext, ReworkContextRequest{
			Card:         in.Card,
			ClaimID:      claimID,
			FencingToken: fencingToken,
			Workspace:    in.Card.Workspace,
			RunIDs:       runIDs,
			From:         event.From,
			To:           event.To,
			Trigger:      trigger,
			Actor:        event.Actor,
			ActorType:    event.ActorType,
		}).Get(actx, &resolved); err != nil {
			return err
		}
		if resolved.Target.Status == PRStatusMerged {
			pullURL := strings.TrimSpace(resolved.Target.URL)
			if pullURL == "" {
				pullURL = fmt.Sprintf("https://github.com/%s/pull/%d",
					resolved.Target.Repository, resolved.Target.Number)
			}
			return failCardForMergedPR(ctx, state, in, event, pullURL,
				resolved.Target.Number, resolved.Target.Repository)
		}
		if trigger == TriggerRejection && strings.TrimSpace(event.Actor) != "" &&
			strings.TrimSpace(resolved.TargetRunID) != "" &&
			strings.TrimSpace(resolved.Target.Repository) != "" && resolved.Target.Number > 0 {
			req := ReworkRejectionRequest{
				Card:           in.Card,
				ClaimID:        claimID,
				FencingToken:   fencingToken,
				EventKey:       in.Card.Key() + "#rework-" + AttemptKey(column, attempt),
				DeliveryID:     event.DeliveryID,
				Workspace:      in.Card.Workspace,
				RunID:          resolved.TargetRunID,
				Repository:     resolved.Target.Repository,
				PullRequest:    resolved.Target.Number,
				PullRequestURL: resolved.Target.URL,
				Reviewer:       event.Actor,
				Reason:         resolved.ReviewReason,
				OccurredAt:     workflow.Now(ctx),
			}
			var ignored any
			if err := workflow.ExecuteActivity(actx, (*Activities).RecordReworkRejection, req).Get(actx, &ignored); err != nil {
				return err
			}
		}
		reworkRun = &resolved
	}

	// The card pins both destinations it will classify this run's outcome
	// against, so the run lands where the card reads a success/failure even if
	// the squad is published again while the run is live.
	failure, _ := failureColumn(in, column)
	success, _ := successColumn(in, column)
	planSummary, taskTitles, briefDigest, turnReason := planContextForRun(*state)
	requestedBy := state.RequestedBy
	if requestedBy.IsZero() {
		requestedBy = pinnedPrincipal
	}

	var targetRunID, targetCommit string
	var targetPR *runs.PullRequest
	if policy.Stage.Action == factory.SquadActionVerify {
		runIDs := make([]string, 0, len(state.Runs))
		for _, runID := range state.Runs {
			if runID != "" {
				runIDs = append(runIDs, runID)
			}
		}
		var target VerificationTargetResult
		if err := workflow.ExecuteActivity(actx, (*Activities).ResolveVerificationTarget, VerificationTargetRequest{
			Card:   in.Card,
			RunIDs: runIDs,
		}).Get(actx, &target); err != nil {
			return err
		}
		if !target.Found {
			reason := target.Reason
			if reason == "" {
				reason = "no verification target is available"
			}
			body := fmt.Sprintf(
				"Verification for %q did not start: %s. "+
					"A verify stage needs an implementing run with a linked pull request and a head commit.",
				column, reason,
			)
			var ignored any
			return workflow.ExecuteActivity(actx, (*Activities).CommentGate, GateCommentRequest{
				Card:         in.Card,
				Marker:       fmt.Sprintf("verify-refused:%s:%d", column, attempt),
				Body:         body,
				ClaimID:      claimID,
				FencingToken: fencingToken,
			}).Get(actx, &ignored)
		}
		targetRunID = target.RunID
		targetCommit = target.TargetCommit
		targetPR = target.PullRequest
	}

	var (
		reworkFeedback string
		reworkBranch   string
		reworkPRUpdate bool
		reworkPR       *runs.PRFeedback
		reworkRepo     string
	)
	if reworkRun != nil {
		feedback := reworkRun.Feedback
		target := reworkRun.Target
		if target.Status == PRStatusOpen && target.Number > 0 &&
			strings.TrimSpace(target.Repository) != "" &&
			strings.TrimSpace(target.Branch) != "" &&
			strings.TrimSpace(target.HeadSHA) != "" {
			reworkBranch = target.Branch
			reworkPRUpdate = true
			reworkRepo = target.Repository
			reworkPR = &runs.PRFeedback{
				Source:            runs.FeedbackSourceRework,
				Repository:        target.Repository,
				PullRequestNumber: target.Number,
				Branch:            target.Branch,
				HeadSHA:           target.HeadSHA,
				OriginalRunID:     target.OriginalRunID,
				Reviewer:          event.Actor,
				Actor:             event.Actor,
				ActorType:         event.ActorType,
				Text:              feedback,
			}
		} else {
			reworkFeedback = feedback
		}
	}

	if err := workflow.ExecuteActivity(actx, (*Activities).StartRun, StartRunRequest{
		Card:              in.Card,
		Stage:             column,
		Role:              policy.Stage.Role,
		Agent:             agent,
		ClaimID:           claimID,
		CardKey:           cardKey,
		FencingToken:      fencingToken,
		DeliveryID:        event.DeliveryID,
		Attempt:           attempt,
		ApprovedBy:        approvedBy,
		FailureColumn:     failure,
		SuccessColumn:     success,
		TargetRunID:       targetRunID,
		TargetCommit:      targetCommit,
		TargetPullRequest: targetPR,
		PlanSummary:       planSummary,
		TaskTitles:        taskTitles,
		BriefDigest:       briefDigest,
		TurnReason:        turnReason,
		RequestedBy:       requestedBy,
		Branch:            reworkBranch,
		PRUpdate:          reworkPRUpdate,
		PRFeedback:        reworkPR,
		Feedback:          reworkFeedback,
		Repository:        reworkRepo,
	}).Get(actx, &started); err != nil {
		return err
	}
	state.Runs[stageScope(column, attempt)] = started.RunID
	if patches.startComment && started.State == StartCreated && strings.TrimSpace(started.RunID) != "" {
		body := renderStartComment(agent, column, attempt, started.RunID, started.Repository)
		if err := commentCard(ctx, state, in.Card,
			"start:"+stageScope(column, attempt), body); err != nil {
			return err
		}
	}
	return nil
}

// renderStartComment tells the card that an agent picked up the work and which
// run and repository it is using. The terminal outcome posts follow on the same
// card thread.
func renderStartComment(agent, column string, attempt int, runID, repository string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Agent `%s` will work on this card.\n\n", agent)
	fmt.Fprintf(&b, "- Run: `%s`\n", runID)
	fmt.Fprintf(&b, "- Stage: `%s`\n", column)
	fmt.Fprintf(&b, "- Attempt: %d\n", attempt)
	if repository = strings.TrimSpace(repository); repository != "" {
		fmt.Fprintf(&b, "- Repository: `%s`\n", repository)
	}
	b.WriteString("\nOutcome will be posted here when the run finishes.")
	return b.String()
}
