package specialistworkflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

// Starter starts independent specialist workflows on the shared task queue.
type Starter struct {
	Client    client.Client
	TaskQueue string
}

// WorkflowID is the deterministic id for one card, workflow definition
// version and trigger key.
func WorkflowID(in Input) string {
	cardKey := ""
	if !in.Card.Ref().IsZero() {
		cardKey = in.Card.Key()
	}
	parts := []string{
		strings.TrimSpace(in.Workspace),
		cardKey,
		strings.TrimSpace(in.Workflow),
		strings.TrimSpace(in.WorkflowVersion),
		strings.TrimSpace(in.Trigger),
		strings.TrimSpace(in.TriggerKey),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "specialist-" + hex.EncodeToString(sum[:])
}

// StartSpecialist implements cardworkflow.SpecialistStarter. A repeated start
// for the same deterministic id is success.
func (s *Starter) StartSpecialist(ctx context.Context, req cardworkflow.SpecialistStartRequest) (string, error) {
	if req.Card.Ref().IsZero() {
		return "", errors.New("specialistworkflow: a card key is required")
	}
	return s.StartInput(ctx, Input{
		Workspace:         strings.TrimSpace(req.Workspace),
		Card:              req.Card,
		Workflow:          strings.TrimSpace(req.Definition.Name),
		WorkflowVersion:   strings.TrimSpace(req.WorkflowVersion),
		Trigger:           strings.TrimSpace(req.Trigger),
		TriggerKey:        strings.TrimSpace(req.TriggerKey),
		Column:            strings.TrimSpace(req.Column),
		Attempt:           req.Attempt,
		TargetRunID:       strings.TrimSpace(req.TargetRunID),
		TargetCommit:      strings.TrimSpace(req.TargetCommit),
		TargetPullRequest: clonePullRequest(req.TargetPullRequest),
		Definition:        req.Definition,
	})
}

// PullRequestInput is one cardless specialist workflow start from a verified
// pull_request webhook delivery.
type PullRequestInput struct {
	Workspace         string
	Workflow          string
	WorkflowVersion   string
	Definition        factory.Workflow
	Repository        string
	PullRequestNumber int
	PullRequestURL    string
	HeadSHA           string
	Branch            string
	BaseSHA           string
	Action            string
	Trigger           string
}

// StartPullRequest starts one specialist workflow for a pull_request action.
// The deterministic trigger key includes repository, pull request, head commit
// and action, so a redelivery or a new head gets the same or a new workflow
// respectively.
func (s *Starter) StartPullRequest(ctx context.Context, req PullRequestInput) (string, error) {
	triggerKey := strings.ToLower(strings.TrimSpace(req.Repository)) + "#" +
		fmt.Sprintf("%d", req.PullRequestNumber) + "@" +
		strings.ToLower(strings.TrimSpace(req.HeadSHA)) + ":" +
		strings.ToLower(strings.TrimSpace(req.Action))
	trigger := strings.TrimSpace(req.Trigger)
	if trigger == "" {
		trigger = specialist.TriggerPullRequest
	}
	return s.StartInput(ctx, Input{
		Workspace:       strings.TrimSpace(req.Workspace),
		Workflow:        strings.TrimSpace(req.Workflow),
		WorkflowVersion: strings.TrimSpace(req.WorkflowVersion),
		Trigger:         trigger,
		TriggerKey:      triggerKey,
		Repository:      strings.ToLower(strings.TrimSpace(req.Repository)),
		TargetCommit:    strings.TrimSpace(req.HeadSHA),
		TargetPullRequest: &runs.PullRequest{
			URL:        strings.TrimSpace(req.PullRequestURL),
			Number:     req.PullRequestNumber,
			Branch:     strings.TrimSpace(req.Branch),
			BaseCommit: strings.TrimSpace(req.BaseSHA),
			HeadCommit: strings.TrimSpace(req.HeadSHA),
		},
		Definition: req.Definition,
	})
}

// ScheduleRequest is one scheduled cardless specialist start for a repository
// ref and deterministic time slot.
type ScheduleRequest struct {
	Workspace       string
	Workflow        string
	WorkflowVersion string
	Definition      factory.Workflow
	Repository      string
	Ref             string
	HeadSHA         string
	Slot            string
}

// StartSchedule starts one scheduled specialist workflow. The trigger key
// contains the slot, not the head commit, so a restart inside a slot dedupes
// while the checked head is stored with the result.
func (s *Starter) StartSchedule(ctx context.Context, req ScheduleRequest) (string, error) {
	repository := strings.ToLower(strings.TrimSpace(req.Repository))
	ref := strings.TrimSpace(req.Ref)
	triggerKey := repository + "@" + ref + "@" + strings.TrimSpace(req.Slot)
	return s.StartInput(ctx, Input{
		Workspace:       strings.TrimSpace(req.Workspace),
		Workflow:        strings.TrimSpace(req.Workflow),
		WorkflowVersion: strings.TrimSpace(req.WorkflowVersion),
		Trigger:         specialist.TriggerSchedule,
		TriggerKey:      triggerKey,
		Repository:      repository,
		TargetCommit:    strings.TrimSpace(req.HeadSHA),
		Definition:      req.Definition,
	})
}

// StartInput starts one specialist workflow from a complete validated input.
func (s *Starter) StartInput(ctx context.Context, in Input) (string, error) {
	if s == nil || s.Client == nil {
		return "", errors.New("specialistworkflow: starter has no Temporal client")
	}
	if s.TaskQueue == "" {
		return "", errors.New("specialistworkflow: starter has no task queue")
	}
	if err := validateInput(in); err != nil {
		return "", err
	}
	id := WorkflowID(in)
	options := client.StartWorkflowOptions{
		ID:                    id,
		TaskQueue:             s.TaskQueue,
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}
	if _, err := s.Client.ExecuteWorkflow(ctx, options, SpecialistWorkflow, in); err != nil {
		var started *serviceerror.WorkflowExecutionAlreadyStarted
		if errors.As(err, &started) {
			return id, nil
		}
		return "", err
	}
	return id, nil
}

// CardSignaler signals a running card workflow with a specialist result
// event. A closed or missing card execution is ignored: the result remains in
// the store and on the pull request.
type CardSignaler struct {
	Client client.Client
}

// SignalCard signals a card workflow event, ignoring a closed or missing card
// execution: the stored result remains discoverable.
func (s *CardSignaler) SignalCard(ctx context.Context, cardKey string, event cardworkflow.CardEvent) error {
	if s == nil || s.Client == nil {
		return nil
	}
	cardKey = strings.TrimSpace(cardKey)
	if cardKey == "" {
		return errors.New("specialistworkflow: card key is required")
	}
	if err := s.Client.SignalWorkflow(ctx, cardKey, "", cardworkflow.SignalCardEvent, event); err != nil {
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			return nil
		}
		return err
	}
	return nil
}

// NotifySpecialistResult implements Activities' CardNotifier.
func (s *CardSignaler) NotifySpecialistResult(ctx context.Context, cardKey string, event cardworkflow.CardEvent) error {
	return s.SignalCard(ctx, cardKey, event)
}
