// Package specialistworkflow runs team-defined specialist workflows
// independently of the card workflow. It starts bounded read-only analysis
// runs on the pinned verification target, stores one fail-closed result,
// optionally comments on the linked pull request, and signals the card with
// the result id. It never moves a card or approves a gate.
package specialistworkflow

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

// WorkflowType is the registered Temporal workflow type.
const WorkflowType = "SpecialistWorkflow"

// Input is the pinned specialist workflow invocation.
type Input struct {
	Workspace         string               `json:"workspace"`
	Card              cardworkflow.CardRef `json:"card"`
	Workflow          string               `json:"workflow"`
	WorkflowVersion   string               `json:"workflow_version"`
	Trigger           string               `json:"trigger"`
	TriggerKey        string               `json:"trigger_key"`
	Repository        string               `json:"repository,omitempty"`
	Column            string               `json:"column,omitempty"`
	Attempt           int                  `json:"attempt,omitempty"`
	TargetRunID       string               `json:"target_run_id"`
	TargetCommit      string               `json:"target_commit"`
	TargetPullRequest *runs.PullRequest    `json:"target_pull_request,omitempty"`
	Definition        factory.Workflow     `json:"definition"`
}

// Outcome reports the stored result identity.
type Outcome struct {
	ResultID string `json:"result_id"`
	Status   string `json:"status"`
	Steps    int    `json:"steps"`
}

// SpecialistWorkflow executes one specialist definition. Each bound verify
// agent runs as an ordinary read-only run in parallel; every step is collected
// before one bounded result is stored and published.
func SpecialistWorkflow(ctx workflow.Context, in Input) (Outcome, error) {
	if err := validateInput(in); err != nil {
		return Outcome{}, err
	}
	var acts *Activities
	runTimeout := time.Duration(in.Definition.Limits.TimeoutSeconds)*time.Second + 20*time.Minute
	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: runTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    30 * time.Second,
			MaximumAttempts:    3,
		},
	})

	futures := make([]workflow.Future, 0, len(in.Definition.Agents))
	for _, agent := range in.Definition.Agents {
		futures = append(futures, workflow.ExecuteActivity(actx, acts.RunAnalysis, AnalysisRequest{
			Input: in,
			Agent: agent,
		}))
	}
	steps := make([]specialist.Step, 0, len(futures))
	for i, future := range futures {
		var analysis AnalysisOutcome
		if err := future.Get(actx, &analysis); err != nil {
			return Outcome{}, fmt.Errorf("specialistworkflow: run analysis %q: %w", in.Definition.Agents[i], err)
		}
		steps = append(steps, analysis.Step)
	}

	result := specialist.Result{Rubric: specialist.RubricVersion, Steps: steps}
	if _, err := result.Validate(); err != nil {
		firstRun := ""
		if len(steps) > 0 {
			firstRun = steps[0].RunID
		}
		result = specialist.Result{
			Rubric: specialist.RubricVersion,
			Steps: []specialist.Step{{
				Agent:  "specialist-workflow",
				RunID:  firstRun,
				Result: specialist.ResultFail,
				Review: "specialist result failed validation",
			}},
		}
		if firstRun == "" {
			result.Steps[0].RunID = "none"
		}
	}

	publishCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    30 * time.Second,
			MaximumAttempts:    4,
		},
	})
	var published PublishOutcome
	if err := workflow.ExecuteActivity(publishCtx, acts.PublishResult, PublishRequest{
		Input:  in,
		Result: result,
	}).Get(publishCtx, &published); err != nil {
		return Outcome{}, fmt.Errorf("specialistworkflow: publish result: %w", err)
	}

	notifyCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    10 * time.Second,
			MaximumAttempts:    4,
		},
	})
	event := cardworkflow.CardEvent{
		DeliveryID: "specialist-result:" + published.Record.ID,
		Kind:       cardworkflow.EventSpecialistResult,
		Event:      "specialist_result",
		Action:     published.Record.Status,
		OccurredAt: workflow.Now(ctx),
		Principal:  principal.System("specialist:" + in.Workflow),
		Specialist: &cardworkflow.SpecialistEvent{
			ResultID:        published.Record.ID,
			Workflow:        published.Record.Workflow,
			WorkflowVersion: published.Record.WorkflowVersion,
			Status:          published.Record.Status,
			Trigger:         published.Record.Trigger,
			TriggerKey:      published.Record.TriggerKey,
		},
	}
	if !in.Card.Ref().IsZero() {
		var notified any
		if err := workflow.ExecuteActivity(notifyCtx, acts.NotifyCard, NotifyRequest{
			CardKey: in.Card.Key(),
			Event:   event,
		}).Get(notifyCtx, &notified); err != nil {
			return Outcome{}, fmt.Errorf("specialistworkflow: notify card: %w", err)
		}
	}
	return Outcome{ResultID: published.Record.ID, Status: published.Record.Status, Steps: len(result.Steps)}, nil
}

func validateInput(in Input) error {
	switch {
	case strings.TrimSpace(in.Workspace) == "":
		return errors.New("specialistworkflow: workspace is required")
	case strings.TrimSpace(in.Workflow) == "":
		return errors.New("specialistworkflow: workflow is required")
	case strings.TrimSpace(in.WorkflowVersion) == "":
		return errors.New("specialistworkflow: workflow version is required")
	case len(in.Definition.Agents) == 0:
		return errors.New("specialistworkflow: definition has no agents")
	case !in.Card.Ref().IsZero() && strings.TrimSpace(in.TargetRunID) == "":
		return errors.New("specialistworkflow: card-started specialist workflow requires a target run id")
	case strings.TrimSpace(in.TargetCommit) == "":
		return errors.New("specialistworkflow: target commit is required")
	case in.TargetPullRequest == nil && strings.TrimSpace(in.Repository) == "":
		return errors.New("specialistworkflow: target pull request or repository is required")
	}
	return nil
}
