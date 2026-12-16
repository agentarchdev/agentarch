package workflow

import (
	"fmt"
	"strings"
	"time"

	sdkworkflow "go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// ApprovalSignal is the payload the approval endpoint sends. Workflow history
// only holds plain values. ApprovedBy and Approver are populated when the user
// verifier authenticated the caller (OIDC/JWT).
type ApprovalSignal struct {
	Decision   runs.ApprovalDecision `json:"decision"`
	Reason     string                `json:"reason,omitempty"`
	ApprovedBy string                `json:"approved_by,omitempty"`
	Approver   principal.Principal   `json:"approver,omitzero"`
}

// approvalOutcome is what the workflow learned while waiting.
type approvalOutcome struct {
	// Decided is true when a signal arrived; Decision and Reason describe it.
	Decided    bool
	Decision   runs.ApprovalDecision
	Reason     string
	ApprovedBy string
	Approver   principal.Principal
	// TimedOut is true when no signal arrived within the window.
	TimedOut bool
}

// awaitApproval blocks until a decision arrives, the approval window expires,
// or the workflow is canceled. Temporal buffers a signal sent before this
// call, so a caller that approves immediately after create is not lost. A
// signal that names no decision the platform understands is ignored and the
// wait continues, so a malformed signal cannot approve a run by accident.
func awaitApproval(ctx sdkworkflow.Context, window time.Duration) approvalOutcome {
	decisions := sdkworkflow.GetSignalChannel(ctx, runs.ApprovalSignalName)
	timer := sdkworkflow.NewTimer(ctx, window)

	for {
		var outcome approvalOutcome
		selector := sdkworkflow.NewSelector(ctx)
		selector.AddReceive(decisions, func(channel sdkworkflow.ReceiveChannel, _ bool) {
			var signal ApprovalSignal
			channel.Receive(ctx, &signal)
			outcome.Decided = true
			outcome.Decision = signal.Decision
			outcome.Reason = signal.Reason
			outcome.ApprovedBy = signal.ApprovedBy
			outcome.Approver = signal.Approver
		})
		selector.AddFuture(timer, func(sdkworkflow.Future) {
			outcome.TimedOut = true
		})
		selector.Select(ctx)
		if outcome.Decided && !outcome.Decision.Valid() {
			continue
		}
		return outcome
	}
}

// approvalTimeoutError is the terminal error a run records when no caller
// answers its approval request.
func approvalTimeoutError(window time.Duration) string {
	return fmt.Sprintf("approval timed out after %s", window)
}

// approvalRejectionError is the terminal error a run records when a caller
// rejects it. The reason is the caller's own words.
func approvalRejectionError(reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return "rejected by an approver"
	}
	return "rejected by an approver: " + reason
}
