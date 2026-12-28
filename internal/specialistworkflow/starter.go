package specialistworkflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
)

// Starter starts independent specialist workflows on the shared task queue.
type Starter struct {
	Client    client.Client
	TaskQueue string
}

// WorkflowID is the deterministic id for one card, workflow definition
// version and trigger key.
func WorkflowID(in Input) string {
	parts := []string{
		strings.TrimSpace(in.Workspace),
		in.Card.Key(),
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
	if s == nil || s.Client == nil {
		return "", errors.New("specialistworkflow: starter has no Temporal client")
	}
	if s.TaskQueue == "" {
		return "", errors.New("specialistworkflow: starter has no task queue")
	}
	if req.Card.Key() == "" {
		return "", errors.New("specialistworkflow: a card key is required")
	}
	if len(req.Definition.Agents) == 0 {
		return "", errors.New("specialistworkflow: definition has no agents")
	}
	in := Input{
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
