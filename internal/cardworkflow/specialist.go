package cardworkflow

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

// SpecialistStarter starts an independent specialist workflow with a
// deterministic workflow id. A repeated start for the same id is treated as
// success.
type SpecialistStarter interface {
	StartSpecialist(ctx context.Context, req SpecialistStartRequest) (string, error)
}

// SpecialistStartRequest pins one advisory specialist run to the card, the
// snapshot's workflow definition, and the verification target.
type SpecialistStartRequest struct {
	Workspace         string
	Card              CardRef
	Definition        factory.Workflow
	WorkflowVersion   string
	Trigger           string
	TriggerKey        string
	Column            string
	Attempt           int
	TargetRunID       string
	TargetCommit      string
	TargetPullRequest *runs.PullRequest
	ClaimID           string
	FencingToken      int64
}

// SpecialistResultRequest asks to publish one stored specialist result to the
// card when the workflow asked for card comments.
type SpecialistResultRequest struct {
	Card         CardRef
	ResultID     string
	ClaimID      string
	FencingToken int64
	Comment      bool
}

// SpecialistResultOutcome reports what the card result publication did.
type SpecialistResultOutcome struct {
	Found     bool
	Commented bool
	Workflow  string
	Status    string
}

// StartSpecialistWorkflow starts one specialist workflow for an advisory
// column trigger. The activity is fenced so a stale card lease cannot start
// new work.
func (a *Activities) StartSpecialistWorkflow(ctx context.Context, req SpecialistStartRequest) (string, error) {
	if req.FencingToken != 0 {
		if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
			return "", err
		}
	}
	if a.SpecialistStarter == nil {
		return "", errors.New("cardworkflow: no specialist starter")
	}
	return a.SpecialistStarter.StartSpecialist(ctx, req)
}

// PublishSpecialistResult loads a stored result, verifies it belongs to the
// card, and posts the one marked card comment when the workflow asked for it.
func (a *Activities) PublishSpecialistResult(ctx context.Context, req SpecialistResultRequest) (SpecialistResultOutcome, error) {
	if req.FencingToken != 0 {
		if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
			return SpecialistResultOutcome{}, err
		}
	}
	if strings.TrimSpace(req.ResultID) == "" {
		return SpecialistResultOutcome{}, errors.New("cardworkflow: specialist result id is required")
	}
	if a.Specialists == nil {
		return SpecialistResultOutcome{}, errors.New("cardworkflow: specialist result store is not configured")
	}
	record, err := a.Specialists.Get(ctx, req.ResultID)
	if errors.Is(err, specialist.ErrNotFound) {
		return SpecialistResultOutcome{Found: false}, nil
	}
	if err != nil {
		return SpecialistResultOutcome{}, err
	}
	if record.CardKey != "" && record.CardKey != req.Card.Key() {
		return SpecialistResultOutcome{}, fmt.Errorf("cardworkflow: specialist result %s belongs to another card", record.ID)
	}
	outcome := SpecialistResultOutcome{Found: true, Workflow: record.Workflow, Status: record.Status}
	if !req.Comment {
		return outcome, nil
	}
	if a.Boards == nil {
		return outcome, nil
	}
	adapter, err := a.Boards(ctx, req.Card.Workspace)
	if err != nil {
		return SpecialistResultOutcome{}, err
	}
	if adapter == nil {
		return outcome, nil
	}
	marker := "specialist-result:" + record.ID
	body := specialist.RenderComment(record) + "\n\n<!-- " + marker + " -->"
	if err := adapter.Comment(ctx, itemRef(req.Card), body, marker); err != nil {
		return SpecialistResultOutcome{}, err
	}
	outcome.Commented = true
	return outcome, nil
}

// specialistTriggersPatched gates advisory trigger starts. A fresh card
// carries the answer in state; a pre-patch card asks per delivery so a
// recorded history keeps its old branch.
func specialistTriggersPatched(ctx workflow.Context, event CardEvent, patches cardPatches) bool {
	if patches.specialist {
		return true
	}
	return askVersion(ctx, patchSpecialistTrigger+event.DeliveryID) >= 1
}

func specialistResultPatched(ctx workflow.Context, event CardEvent, patches cardPatches) bool {
	if patches.specialist {
		return true
	}
	return askVersion(ctx, patchSpecialistResult+event.DeliveryID) >= 1
}

// startSpecialistTriggers starts the pinned advisory workflows whose trigger
// names column. It records each start in state before the next delivery can
// replay it, and skips a trigger when the card has no linked-commit target.
func startSpecialistTriggers(
	ctx workflow.Context, state *CardState, in Input, column string, attempt int,
	actx workflow.Context,
) error {
	if len(in.Workflows) == 0 {
		return nil
	}
	names := make([]string, 0, len(in.Workflows))
	for name, definition := range in.Workflows {
		for _, trigger := range definition.Triggers {
			if strings.TrimSpace(trigger.On) == factory.WorkflowTriggerColumn &&
				strings.TrimSpace(trigger.Column) == column &&
				(trigger.Mode == "" || trigger.Mode == factory.WorkflowTriggerModeAdvisory) {
				names = append(names, name)
				break
			}
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	if state.SpecialistTriggers == nil {
		state.SpecialistTriggers = make(map[string]string)
	}
	triggerKey := stageScope(column, attempt)
	claimID, token := claimFence(state)

	var (
		targetResolved bool
		target         VerificationTargetResult
		targetOnce     = func() error {
			if targetResolved {
				return nil
			}
			targetResolved = true
			runIDs := make([]string, 0, len(state.Runs))
			seen := map[string]bool{}
			for _, runID := range state.Runs {
				runID = strings.TrimSpace(runID)
				if runID != "" && !seen[runID] {
					seen[runID] = true
					runIDs = append(runIDs, runID)
				}
			}
			if len(runIDs) == 0 {
				return nil
			}
			return workflow.ExecuteActivity(actx, (*Activities).ResolveVerificationTarget, VerificationTargetRequest{
				Card:   in.Card,
				RunIDs: runIDs,
			}).Get(actx, &target)
		}
	)

	for _, name := range names {
		key := triggerKey + "|" + name
		if _, done := state.SpecialistTriggers[key]; done {
			continue
		}
		definition := in.Workflows[name]
		if err := targetOnce(); err != nil {
			return err
		}
		if !targetResolved || !target.Found {
			state.SpecialistTriggers[key] = "skipped:no-target"
			reason := target.Reason
			if reason == "" {
				reason = "no implementing run with a linked pull request and head commit"
			}
			decision := RecordDecisionRequest{
				ID:         "specialist_skipped:" + state.ClaimID + ":" + key,
				Kind:       "specialist_skipped",
				OccurredAt: workflow.Now(ctx),
				Outcome: map[string]any{
					"workflow": name, "column": column, "attempt": attempt, "reason": reason,
				},
				Why:              "specialist workflow skipped: " + reason,
				SourceDeliveryID: "",
			}
			applyPrincipal(&decision, principal.System("specialist-trigger"))
			if err := recordCardDecision(ctx, state, in, decision); err != nil {
				return err
			}
			continue
		}
		var workflowID string
		err := workflow.ExecuteActivity(actx, (*Activities).StartSpecialistWorkflow, SpecialistStartRequest{
			Workspace:         in.Card.Workspace,
			Card:              in.Card,
			Definition:        definition,
			WorkflowVersion:   in.PolicyVersion,
			Trigger:           factory.WorkflowTriggerColumn,
			TriggerKey:        triggerKey,
			Column:            column,
			Attempt:           attempt,
			TargetRunID:       target.RunID,
			TargetCommit:      target.TargetCommit,
			TargetPullRequest: clonePullRequest(target.PullRequest),
			ClaimID:           claimID,
			FencingToken:      token,
		}).Get(actx, &workflowID)
		if err != nil {
			return err
		}
		state.SpecialistTriggers[key] = "started:" + workflowID
		decision := RecordDecisionRequest{
			ID:         "specialist_started:" + state.ClaimID + ":" + key,
			Kind:       "specialist_started",
			OccurredAt: workflow.Now(ctx),
			Outcome: map[string]any{
				"workflow": name, "workflow_version": in.PolicyVersion, "workflow_id": workflowID,
				"column": column, "attempt": attempt, "trigger": factory.WorkflowTriggerColumn,
				"trigger_key": triggerKey, "target_run_id": target.RunID, "target_commit": target.TargetCommit,
			},
			Why: "advisory specialist workflow started",
		}
		applyPrincipal(&decision, principal.System("specialist-trigger"))
		if err := recordCardDecision(ctx, state, in, decision); err != nil {
			return err
		}
	}
	return nil
}

// handleSpecialistResult records one specialist result and posts the card
// comment when the pinned workflow enables card_comment.
func handleSpecialistResult(
	ctx workflow.Context, state *CardState, in Input, event CardEvent, actx workflow.Context,
) error {
	ev := event.Specialist
	if ev == nil || strings.TrimSpace(ev.ResultID) == "" {
		return nil
	}
	comment := false
	if definition, ok := in.Workflows[ev.Workflow]; ok {
		comment = definition.Outputs.CardComment
	}
	claimID, token := claimFence(state)
	var outcome SpecialistResultOutcome
	if err := workflow.ExecuteActivity(actx, (*Activities).PublishSpecialistResult, SpecialistResultRequest{
		Card:         in.Card,
		ResultID:     ev.ResultID,
		ClaimID:      claimID,
		FencingToken: token,
		Comment:      comment,
	}).Get(actx, &outcome); err != nil {
		return err
	}
	if !outcome.Found {
		return nil
	}
	p := eventPrincipal(state, in, event)
	if p.IsZero() {
		p = principal.System("specialist:" + ev.Workflow)
	}
	decision := RecordDecisionRequest{
		ID:         "specialist_result:" + ev.ResultID,
		Kind:       "specialist_result",
		OccurredAt: workflow.Now(ctx),
		Outcome: map[string]any{
			"result_id": ev.ResultID, "workflow": ev.Workflow,
			"workflow_version": ev.WorkflowVersion, "status": outcome.Status,
			"trigger": ev.Trigger, "trigger_key": ev.TriggerKey,
			"card_commented": outcome.Commented,
		},
		Why:              "specialist workflow result recorded",
		SourceDeliveryID: event.DeliveryID,
	}
	applyPrincipal(&decision, p)
	return recordCardDecision(ctx, state, in, decision)
}
