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
	Found             bool
	Commented         bool
	Workflow          string
	Status            string
	Repository        string
	PullRequestNumber int
	HeadSHA           string
	Branch            string
	OriginalRunID     string
	Feedback          string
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

// SpecialistStageResult is one workflow outcome rendered in the stage comment.
type SpecialistStageResult struct {
	Workflow string `json:"workflow"`
	Status   string `json:"status"`
	ResultID string `json:"result_id,omitempty"`
}

// CompleteSpecialistStageRequest asks for the governed card move and comment
// when every blocking workflow for a stage has a result.
type CompleteSpecialistStageRequest struct {
	Card         CardRef
	ClaimID      string
	FencingToken int64
	Column       string
	TargetColumn string
	Attempt      int
	Key          string
	Outcome      string
	Marker       string
	Results      []SpecialistStageResult
}

// CompleteSpecialistStageOutcome reports whether the card moved or was kept
// where it is because a person moved it first.
type CompleteSpecialistStageOutcome struct {
	Moved     bool
	Kept      bool
	Commented bool
	Column    string
}

// CompleteSpecialistStage moves the card to its success or failure column and
// posts one marker-deduped summary comment, both fenced by the card claim. A
// card a person already moved from the workflow column is kept where it is.
func (a *Activities) CompleteSpecialistStage(ctx context.Context, req CompleteSpecialistStageRequest) (CompleteSpecialistStageOutcome, error) {
	if req.FencingToken != 0 {
		if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
			return CompleteSpecialistStageOutcome{}, err
		}
	}
	column := strings.TrimSpace(req.Column)
	target := strings.TrimSpace(req.TargetColumn)
	if column == "" || target == "" {
		return CompleteSpecialistStageOutcome{}, errors.New("cardworkflow: specialist stage column and target column are required")
	}
	if strings.EqualFold(column, target) {
		return CompleteSpecialistStageOutcome{Kept: true, Column: column}, nil
	}
	if a.Boards == nil {
		return CompleteSpecialistStageOutcome{}, errors.New("cardworkflow: no board is configured")
	}
	adapter, err := a.Boards(ctx, req.Card.Workspace)
	if err != nil {
		return CompleteSpecialistStageOutcome{}, err
	}
	if adapter == nil {
		return CompleteSpecialistStageOutcome{}, errors.New("cardworkflow: board adapter is not configured")
	}
	item, err := adapter.Read(ctx, itemRef(req.Card))
	if err != nil {
		return CompleteSpecialistStageOutcome{}, err
	}
	if !strings.EqualFold(strings.TrimSpace(item.Column), column) {
		return CompleteSpecialistStageOutcome{Kept: true, Column: item.Column}, nil
	}
	marker := strings.TrimSpace(req.Marker)
	if marker == "" {
		marker = "specialist-stage:" + strings.TrimSpace(req.Key) + ":" + strings.TrimSpace(req.Outcome)
	}
	if err := adapter.Move(ctx, itemRef(req.Card), target); err != nil {
		return CompleteSpecialistStageOutcome{}, err
	}
	body := renderSpecialistStageComment(req)
	body += "\n\n<!-- " + marker + " -->"
	if err := adapter.Comment(ctx, itemRef(req.Card), body, marker); err != nil {
		return CompleteSpecialistStageOutcome{Moved: true, Column: target}, err
	}
	return CompleteSpecialistStageOutcome{Moved: true, Commented: true, Column: target}, nil
}

func renderSpecialistStageComment(req CompleteSpecialistStageRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Specialist stage %q (attempt %d) result: **%s**.\n\n",
		escapeGateInline(strings.TrimSpace(req.Column)), req.Attempt, escapeGateInline(strings.TrimSpace(req.Outcome)))
	for _, item := range req.Results {
		fmt.Fprintf(&b, "- %s: **%s**",
			escapeGateInline(strings.TrimSpace(item.Workflow)), escapeGateInline(strings.TrimSpace(item.Status)))
		if id := strings.TrimSpace(item.ResultID); id != "" {
			fmt.Fprintf(&b, " (result `%s`)", escapeGateInline(id))
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "\nCard moved to %q.", escapeGateInline(strings.TrimSpace(req.TargetColumn)))
	return b.String()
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
	outcome := SpecialistResultOutcome{
		Found: true, Workflow: record.Workflow, Status: record.Status,
		Repository: record.Repository, PullRequestNumber: record.PullRequestNumber,
		HeadSHA: record.HeadSHA, Branch: record.Branch, OriginalRunID: record.OriginalRunID,
		Feedback: clipGateRunes(specialist.RenderComment(record), runs.MaxPRFeedbackRunes),
	}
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
	patches cardPatches,
) error {
	ev := event.Specialist
	if ev == nil || strings.TrimSpace(ev.ResultID) == "" {
		return nil
	}
	comment := false
	requestRework := false
	definition, knownWorkflow := in.Workflows[ev.Workflow]
	if knownWorkflow {
		comment = definition.Outputs.CardComment
		requestRework = definition.Outputs.RequestRework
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
	if err := recordCardDecision(ctx, state, in, decision); err != nil {
		return err
	}
	blockingMatch := specialistPendingIncludes(state, ev.Workflow)
	if outcome.Status != "pass" && requestRework && !blockingMatch {
		if err := requestSpecialistRework(ctx, state, in, event, actx, patches, outcome, ev.Workflow); err != nil {
			return err
		}
	}
	return handleSpecialistStageResult(ctx, state, in, event, actx, patches, outcome.Status, ev.ResultID)
}

func specialistPendingIncludes(state *CardState, workflowName string) bool {
	pending := state.SpecialistPending
	if pending == nil || pending.Column != state.Stage || pending.Attempt != currentAttempt(*state) {
		return false
	}
	for _, name := range pending.Workflows {
		if name == workflowName {
			return true
		}
	}
	return false
}

// requestSpecialistRework feeds a failed specialist result into the existing
// bounded PR-feedback path. The existing per-card cap, per-head dedupe, branch
// guards and closed/merged stops all apply; an unlinked or cardless result is
// ignored.
func requestSpecialistRework(
	ctx workflow.Context, state *CardState, in Input, event CardEvent, actx workflow.Context,
	patches cardPatches, outcome SpecialistResultOutcome, workflowName string,
) error {
	if !patches.prFeedback {
		return nil
	}
	repo := strings.TrimSpace(outcome.Repository)
	branch := strings.TrimSpace(outcome.Branch)
	head := strings.TrimSpace(outcome.HeadSHA)
	original := strings.TrimSpace(outcome.OriginalRunID)
	if repo == "" || outcome.PullRequestNumber <= 0 || head == "" || original == "" ||
		!runs.ValidRunBranch(branch) || strings.TrimSpace(outcome.Feedback) == "" {
		return nil
	}
	synthetic := CardEvent{
		DeliveryID: "specialist-rework:" + event.Specialist.ResultID,
		Kind:       EventPRFeedback,
		Event:      "pull_request",
		Action:     "specialist",
		OccurredAt: workflow.Now(ctx),
		Principal:  principal.System("specialist:" + workflowName),
		PRFeedback: &runs.PRFeedback{
			Source:            runs.FeedbackSourceSpecialist,
			Repository:        repo,
			PullRequestNumber: outcome.PullRequestNumber,
			Branch:            branch,
			HeadSHA:           head,
			OriginalRunID:     original,
			Text:              outcome.Feedback,
		},
	}
	return apply(ctx, state, in, synthetic, patches)
}

// stageWorkflowNames returns the blocking workflow names a stage binds, in
// declaration order, without duplicates.
func stageWorkflowNames(stage factory.SquadStage) []string {
	names := make([]string, 0, 1+len(stage.Workflows))
	seen := make(map[string]bool, 1+len(stage.Workflows))
	add := func(raw string) {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		names = append(names, name)
	}
	add(stage.Workflow)
	for _, name := range stage.Workflows {
		add(name)
	}
	return names
}

// startSpecialistStage starts every workflow bound to a blocking workflow
// stage and records the pending join. A stage with no target link refuses
// with one comment and starts nothing.
func startSpecialistStage(
	ctx workflow.Context, state *CardState, in Input, column string, attempt int,
	actx workflow.Context,
) error {
	names := stageWorkflowNames(in.Columns[column].Stage)
	if len(names) == 0 {
		return nil
	}
	key := stageScope(column, attempt)
	if state.SpecialistStages == nil {
		state.SpecialistStages = make(map[string]string)
	}
	if _, started := state.SpecialistStages[key]; started {
		return nil
	}
	runIDs := make([]string, 0, len(state.Runs))
	seen := make(map[string]bool, len(state.Runs))
	for _, runID := range state.Runs {
		runID = strings.TrimSpace(runID)
		if runID != "" && !seen[runID] {
			seen[runID] = true
			runIDs = append(runIDs, runID)
		}
	}
	var target VerificationTargetResult
	if len(runIDs) > 0 {
		if err := workflow.ExecuteActivity(actx, (*Activities).ResolveVerificationTarget, VerificationTargetRequest{
			Card:   in.Card,
			RunIDs: runIDs,
		}).Get(actx, &target); err != nil {
			return err
		}
	}
	claimID, token := claimFence(state)
	if !target.Found {
		reason := strings.TrimSpace(target.Reason)
		if reason == "" {
			reason = "no implementing run with a linked pull request and head commit"
		}
		state.SpecialistStages[key] = "refused:no-target"
		decision := RecordDecisionRequest{
			ID:         "specialist_stage_refused:" + state.ClaimID + ":" + key,
			Kind:       "specialist_skipped",
			OccurredAt: workflow.Now(ctx),
			Outcome: map[string]any{
				"column": column, "attempt": attempt, "workflows": names, "reason": reason,
			},
			Why: "specialist workflow stage did not start: " + reason,
		}
		applyPrincipal(&decision, principal.System("specialist-stage"))
		if err := recordCardDecision(ctx, state, in, decision); err != nil {
			return err
		}
		return commentCard(ctx, state, in.Card, "specialist-refused:"+key,
			fmt.Sprintf("Specialist stage %q did not start: %s. "+
				"A blocking workflow stage needs an implementing run with a linked pull request and head commit.",
				column, reason))
	}
	triggerKey := "stage:" + key
	startedIDs := make([]string, 0, len(names))
	for _, name := range names {
		definition := in.Workflows[name]
		var workflowID string
		if err := workflow.ExecuteActivity(actx, (*Activities).StartSpecialistWorkflow, SpecialistStartRequest{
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
		}).Get(actx, &workflowID); err != nil {
			return err
		}
		startedIDs = append(startedIDs, workflowID)
		decision := RecordDecisionRequest{
			ID:         "specialist_stage_started:" + state.ClaimID + ":" + key + "|" + name,
			Kind:       "specialist_started",
			OccurredAt: workflow.Now(ctx),
			Outcome: map[string]any{
				"workflow": name, "workflow_version": in.PolicyVersion, "workflow_id": workflowID,
				"column": column, "attempt": attempt, "trigger": factory.WorkflowTriggerColumn,
				"trigger_key": triggerKey, "target_run_id": target.RunID, "target_commit": target.TargetCommit,
			},
			Why: "blocking specialist workflow started",
		}
		applyPrincipal(&decision, principal.System("specialist-stage"))
		if err := recordCardDecision(ctx, state, in, decision); err != nil {
			return err
		}
	}
	state.SpecialistStages[key] = "started"
	state.SpecialistPending = &SpecialistStagePending{
		Column:    column,
		Attempt:   attempt,
		Key:       key,
		Workflows: append([]string(nil), names...),
		Results:   make(map[string]SpecialistStageOutcome, len(names)),
	}
	return nil
}

// handleSpecialistStageResult joins blocking workflow results and routes the
// card once every bound workflow reported. A non-blocking result only records
// and comments through handleSpecialistResult.
func handleSpecialistStageResult(
	ctx workflow.Context, state *CardState, in Input, event CardEvent, actx workflow.Context,
	patches cardPatches, status, resultID string,
) error {
	ev := event.Specialist
	if ev == nil {
		return nil
	}
	pending := state.SpecialistPending
	if pending == nil || pending.Column != state.Stage || pending.Attempt != currentAttempt(*state) {
		return nil
	}
	if strings.TrimSpace(ev.TriggerKey) != "stage:"+pending.Key {
		return nil
	}
	found := false
	for _, name := range pending.Workflows {
		if name == ev.Workflow {
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	if pending.Results == nil {
		pending.Results = make(map[string]SpecialistStageOutcome, len(pending.Workflows))
	}
	if _, done := pending.Results[ev.Workflow]; done {
		return nil
	}
	pending.Results[ev.Workflow] = SpecialistStageOutcome{Status: status, ResultID: resultID}
	if len(pending.Results) < len(pending.Workflows) {
		return nil
	}
	aggregate := "pass"
	results := make([]SpecialistStageResult, 0, len(pending.Workflows))
	for _, name := range pending.Workflows {
		outcome := pending.Results[name]
		if outcome.Status != "pass" {
			aggregate = "fail"
		}
		results = append(results, SpecialistStageResult{
			Workflow: name, Status: outcome.Status, ResultID: outcome.ResultID,
		})
	}
	target := ""
	if aggregate == "pass" {
		if column, ok := successColumn(in, pending.Column); ok {
			target = column
		}
	} else if column, ok := failureColumn(in, pending.Column); ok {
		target = column
	}
	if strings.TrimSpace(target) == "" {
		state.SpecialistPending = nil
		state.SpecialistStages[pending.Key] = "unrouted:" + aggregate
		decision := RecordDecisionRequest{
			ID:         "specialist_stage_unrouted:" + state.ClaimID + ":" + pending.Key + ":" + aggregate,
			Kind:       "specialist_skipped",
			OccurredAt: workflow.Now(ctx),
			Outcome: map[string]any{
				"column": pending.Column, "attempt": pending.Attempt,
				"outcome": aggregate, "workflows": pending.Workflows,
			},
			Why: "specialist workflow stage has no success/failure column to route to",
		}
		applyPrincipal(&decision, principal.System("specialist-stage"))
		if err := recordCardDecision(ctx, state, in, decision); err != nil {
			return err
		}
		return commentCard(ctx, state, in.Card, "specialist-unrouted:"+pending.Key,
			fmt.Sprintf("Specialist stage %q finished with result %q but no success or failure column is configured for it, so the card was not moved.",
				pending.Column, aggregate))
	}
	claimID, token := claimFence(state)
	marker := "specialist-stage:" + pending.Key + ":" + aggregate
	var outcome CompleteSpecialistStageOutcome
	if err := workflow.ExecuteActivity(actx, (*Activities).CompleteSpecialistStage, CompleteSpecialistStageRequest{
		Card:         in.Card,
		ClaimID:      claimID,
		FencingToken: token,
		Column:       pending.Column,
		TargetColumn: target,
		Attempt:      pending.Attempt,
		Key:          pending.Key,
		Outcome:      aggregate,
		Marker:       marker,
		Results:      results,
	}).Get(actx, &outcome); err != nil {
		return err
	}
	state.SpecialistPending = nil
	if outcome.Kept {
		state.SpecialistStages[pending.Key] = "kept:" + aggregate
		decision := RecordDecisionRequest{
			ID:         "specialist_stage_kept:" + state.ClaimID + ":" + pending.Key + ":" + aggregate,
			Kind:       "specialist_skipped",
			OccurredAt: workflow.Now(ctx),
			Outcome: map[string]any{
				"column": pending.Column, "attempt": pending.Attempt,
				"outcome": aggregate, "target": target, "board_column": outcome.Column,
			},
			Why: "specialist workflow stage result arrived after the card left the column",
		}
		applyPrincipal(&decision, principal.System("specialist-stage"))
		return recordCardDecision(ctx, state, in, decision)
	}
	state.SpecialistStages[pending.Key] = aggregate
	decision := RecordDecisionRequest{
		ID:         "specialist_stage_completed:" + state.ClaimID + ":" + pending.Key + ":" + aggregate,
		Kind:       "specialist_stage_completed",
		OccurredAt: workflow.Now(ctx),
		Outcome: map[string]any{
			"column": pending.Column, "attempt": pending.Attempt,
			"outcome": aggregate, "target": target, "workflows": pending.Workflows,
		},
		Why: "blocking specialist workflow stage routed the card",
	}
	applyPrincipal(&decision, principal.System("specialist-stage"))
	if err := recordCardDecision(ctx, state, in, decision); err != nil {
		return err
	}
	// Process the move locally so the destination stage, gate or rework starts
	// even if the board webhook for this move is never delivered. The real
	// delivery later is a no-op because the card is already at the target.
	synthetic := CardEvent{
		DeliveryID: "specialist-stage:" + state.ClaimID + ":" + pending.Key + ":" + aggregate,
		Kind:       EventColumnChanged,
		From:       pending.Column,
		To:         target,
		Event:      "specialist_stage",
		Action:     "completed",
		OccurredAt: workflow.Now(ctx),
		Principal:  principal.System("specialist-stage"),
	}
	return apply(ctx, state, in, synthetic, patches)
}
