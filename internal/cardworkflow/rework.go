package cardworkflow

import (
	"fmt"
	"strconv"
	"strings"

	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/factory"
)

// Verdicts. A delivered move is one of three things: it advances the card into
// a stage this attempt has not run, it reworks a stage this attempt already
// ran, or it changes nothing.
const (
	verdictAdvance = "advance"
	verdictRework  = "rework"
	verdictNoop    = "noop"
)

// failureColumn is the column a stage's failure lands the card on: the stage's
// own on_failure when it names one, and the board's failure column otherwise.
// The run's handoff is pinned from the same two values at create, so the card
// and the run cannot disagree about where a failure goes.
func failureColumn(in Input, from string) (string, bool) {
	stage, ok := in.Columns[from]
	if !ok {
		return "", false
	}
	if stage.Stage.Action != factory.SquadActionAgent &&
		stage.Stage.Action != factory.SquadActionLeader &&
		stage.Stage.Action != factory.SquadActionVerify &&
		stage.Stage.Action != factory.SquadActionWorkflow {
		return "", false
	}
	if target := strings.TrimSpace(stage.Stage.OnFailure); target != "" {
		return target, true
	}
	if target := strings.TrimSpace(in.FailureColumn); target != "" {
		return target, true
	}
	return "", false
}

// successColumn is the column a stage's success lands the card on: the stage's
// own on_success when it names one, and the board's success column otherwise.
func successColumn(in Input, from string) (string, bool) {
	stage, ok := in.Columns[from]
	if !ok {
		return "", false
	}
	if stage.Stage.Action != factory.SquadActionAgent &&
		stage.Stage.Action != factory.SquadActionLeader &&
		stage.Stage.Action != factory.SquadActionVerify &&
		stage.Stage.Action != factory.SquadActionWorkflow {
		return "", false
	}
	if target := strings.TrimSpace(stage.Stage.OnSuccess); target != "" {
		return target, true
	}
	if target := strings.TrimSpace(in.SuccessColumn); target != "" {
		return target, true
	}
	return "", false
}

// ranThisAttempt reports whether this attempt already ran a stage, which is how
// the card tells a rejection from an advance.
func ranThisAttempt(state CardState, column string) bool {
	attempt := currentAttempt(state)
	if _, ran := attemptValue(state.Runs, column, attempt); ran {
		return true
	}
	if _, ran := attemptCount(state.LeaderTurns, column, attempt); ran {
		return true
	}
	if _, ran := state.SpecialistStages[stageScope(column, attempt)]; ran {
		return true
	}
	return false
}

// classify reads one delivered move. The failure edge comes first on purpose: a
// failure may point at a stage that never ran (a Blocked column that fails into
// In Progress), and it is still a rework rather than an advance.
func classify(state CardState, in Input, event CardEvent) (string, string) {
	if state.Stage != "" && event.To == state.Stage {
		return verdictNoop, ""
	}
	if target, ok := failureColumn(in, event.From); ok && target == event.To {
		return verdictRework, TriggerFailure
	}
	if ranThisAttempt(state, event.To) {
		return verdictRework, TriggerRejection
	}
	return verdictAdvance, ""
}

// reworkStage accepts one rework, or refuses it at the cap. stopped reports
// that the card refused: it stays where the board moved it, starts nothing, and
// records why. A stopped card is argued with by a person, not by another
// delivery.
func reworkStage(ctx workflow.Context, state *CardState, in Input, event CardEvent, trigger string) (bool, error) {
	attempt := currentAttempt(*state)
	cap := attemptCap(in)
	next := attempt + 1
	if next > cap {
		return true, stopRework(ctx, state, in, event, trigger, attempt, cap)
	}
	state.Attempt = next
	record := ReworkRecord{
		Attempt:   next,
		From:      event.From,
		To:        event.To,
		Trigger:   trigger,
		By:        strings.TrimSpace(event.Actor),
		ActorType: strings.TrimSpace(event.ActorType),
		Principal: eventPrincipal(state, in, event),
		At:        workflow.Now(ctx),
	}
	if trigger == TriggerFailure {
		if failed, ok := attemptValue(state.Runs, event.From, attempt); ok {
			record.RunID = failed
		}
	}
	state.Reworks = appendBounded(state.Reworks, record, MaxReworks)
	body := fmt.Sprintf(
		"Attempt %d of %d: %q is running again after %s.\n\n"+
			"The card keeps one attempt per round of work, so this run is recorded on attempt %d "+
			"and the work it replaces stays readable.",
		next, cap, event.To, reworkCause(record), next,
	)
	if err := commentCard(ctx, state, in.Card, "rework:"+AttemptKey(event.To, next), body); err != nil {
		return false, err
	}
	recorded := RecordDecisionRequest{
		ID: "rework_recorded:" + event.DeliveryID, Kind: "rework_recorded",
		OccurredAt: workflow.Now(ctx),
		Outcome:    map[string]any{"attempt": next, "from": event.From, "to": event.To, "trigger": trigger},
		Why:        reworkCause(record), SourceDeliveryID: event.DeliveryID,
	}
	applyPrincipal(&recorded, eventPrincipal(state, in, event))
	return false, recordCardDecision(ctx, state, in, recorded)
}

// stopRework records the cap and posts the one comment that says so. It runs
// before any side effect, so the run that asked for the rework has already been
// paid for and nothing new starts.
func stopRework(ctx workflow.Context, state *CardState, in Input, event CardEvent, trigger string, attempt, cap int) error {
	if state.ReworkStop != nil {
		return nil
	}
	state.ReworkStop = &ReworkStop{
		Attempt: attempt,
		Cap:     cap,
		Stage:   event.To,
		Trigger: trigger,
		At:      workflow.Now(ctx),
	}
	body := fmt.Sprintf(
		"Rework stopped at attempt %d of %d, so %q started nothing: %s.\n\n"+
			"The card stays where the board moved it. The cap is pinned on this card when it "+
			"started, so a squad change does not lift it: a person moves the card on to a stage "+
			"this attempt has not run, and that stage starts its own run.",
		attempt, cap, event.To, reworkCause(ReworkRecord{Trigger: trigger, From: event.From, By: event.Actor}),
	)
	if err := commentCard(ctx, state, in.Card, "rework-stop:"+strconv.Itoa(attempt), body); err != nil {
		return err
	}
	recorded := RecordDecisionRequest{
		ID: "rework_stopped:" + event.DeliveryID, Kind: "rework_recorded",
		OccurredAt: workflow.Now(ctx),
		Outcome:    map[string]any{"attempt": attempt, "cap": cap, "to": event.To, "trigger": trigger, "stopped": true},
		Why:        "rework stopped at the attempt cap", SourceDeliveryID: event.DeliveryID,
	}
	applyPrincipal(&recorded, eventPrincipal(state, in, event))
	return recordCardDecision(ctx, state, in, recorded)
}

// reworkCause is the sentence a rework comment uses for why the card went back.
func reworkCause(record ReworkRecord) string {
	if record.Trigger == TriggerFailure {
		return fmt.Sprintf("the run in %q failed", record.From)
	}
	if record.By != "" {
		return fmt.Sprintf("%s rejected the work in %q", record.By, record.From)
	}
	return fmt.Sprintf("the work in %q was rejected", record.From)
}
