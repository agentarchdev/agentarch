package cardworkflow

import (
	"strings"

	"github.com/agentarchdev/agentarch/internal/principal"
)

// normalizeReconcileEvent turns a reconciler signal into the column move the
// missed board delivery would have carried, but only when the run still owns
// the card's current stage and attempt. It returns false when the facts are
// stale or no longer match the card; the caller records the event as a no-op
// so a later redelivery stays deduplicated.
func normalizeReconcileEvent(state CardState, in Input, event *CardEvent) bool {
	if event == nil || event.Kind != EventReconcile || event.Reconcile == nil {
		return false
	}
	facts := event.Reconcile
	runID := strings.TrimSpace(facts.RunID)
	stage := strings.TrimSpace(facts.Stage)
	status := strings.ToLower(strings.TrimSpace(facts.Status))
	attempt := facts.Attempt
	if attempt < 1 {
		attempt = 1
	}
	if runID == "" || stage == "" || !terminalRunStatus(status) {
		return false
	}
	if strings.TrimSpace(state.Stage) != stage || currentAttempt(state) != attempt {
		return false
	}
	stored, ok := attemptValue(state.Runs, stage, attempt)
	if !ok || strings.TrimSpace(stored) != runID {
		return false
	}
	var target string
	if status == "succeeded" {
		target, ok = successColumn(in, stage)
	} else {
		target, ok = failureColumn(in, stage)
	}
	if !ok || strings.TrimSpace(target) == "" {
		return false
	}
	if event.Principal.IsZero() {
		event.Principal = principal.System("card-reconciler")
	}
	event.Kind = EventColumnChanged
	event.From = stage
	event.To = strings.TrimSpace(target)
	event.Event = "reconcile"
	event.Action = "run_terminal"
	return true
}

func terminalRunStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "succeeded", "failed", "canceled", "budget_exhausted":
		return true
	default:
		return false
	}
}
