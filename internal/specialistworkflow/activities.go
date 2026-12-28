package specialistworkflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runcreate"
	"github.com/agentarchdev/agentarch/internal/runs"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

// RunCreator is the control plane's run-creation path.
type RunCreator interface {
	Create(ctx context.Context, req runcreate.Request, idempotencyKey, requestHash string) (runcreate.Result, error)
}

// RunReader reads one run record for terminal polling.
type RunReader interface {
	Get(ctx context.Context, id string) (runs.Run, error)
}

// PRCommenter posts one marked pull-request comment with read-back.
type PRCommenter interface {
	Comment(ctx context.Context, workspace, repository string, number int, body, marker string) error
}

// CardNotifier signals the card workflow with a specialist result event.
type CardNotifier interface {
	NotifySpecialistResult(ctx context.Context, cardKey string, event cardworkflow.CardEvent) error
}

// DecisionStore appends one ledger entry.
type DecisionStore interface {
	Append(ctx context.Context, entry ledger.Entry) (ledger.AppendResult, error)
}

// Activities are the specialist workflow's side effects.
type Activities struct {
	Creator      RunCreator
	Runs         RunReader
	Store        specialist.Store
	PRComments   PRCommenter
	Cards        CardNotifier
	Decisions    DecisionStore
	PollInterval time.Duration
	Now          func() time.Time
}

// AnalysisRequest asks for one analysis agent's read-only run and step result.
type AnalysisRequest struct {
	Input Input
	Agent string
}

// AnalysisOutcome carries the bounded step result.
type AnalysisOutcome struct {
	Step specialist.Step
}

// PublishRequest asks to persist one validated result and its allowed outputs.
type PublishRequest struct {
	Input  Input
	Result specialist.Result
}

// PublishOutcome reports the stored record and PR comment outcome.
type PublishOutcome struct {
	Record      specialist.Record
	PRCommented bool
}

// NotifyRequest signals the card workflow.
type NotifyRequest struct {
	CardKey string
	Event   cardworkflow.CardEvent
}

// RunAnalysis creates one read-only verify run for an agent, waits until it is
// terminal, and converts its verification result into a bounded step. A
// refusal or missing evidence becomes a failed step instead of an error so a
// specialist result is still stored fail-closed.
func (a *Activities) RunAnalysis(ctx context.Context, req AnalysisRequest) (AnalysisOutcome, error) {
	agent := strings.TrimSpace(req.Agent)
	if agent == "" {
		return AnalysisOutcome{}, fmt.Errorf("%w: agent is required", specialist.ErrInvalid)
	}
	repository := inputRepository(req.Input)
	// The workflow budget bounds the whole workflow, so parallel agents each
	// get an equal share of it.
	budget := req.Input.Definition.Limits.BudgetUSD / float64(max(1, len(req.Input.Definition.Agents)))
	timeoutSeconds := req.Input.Definition.Limits.TimeoutSeconds
	targetRunID := strings.TrimSpace(req.Input.TargetRunID)
	if targetRunID == "" {
		// The baked verify runner requires a non-empty target run id env for
		// its prompt; cardless pull-request/manual analysis has no target run.
		targetRunID = "cardless"
	}
	createReq := runcreate.Request{
		WorkspaceID:       req.Input.Workspace,
		Agent:             agent,
		Repository:        repository,
		BudgetUSD:         &budget,
		TimeoutSeconds:    &timeoutSeconds,
		Stage:             "specialist/" + strings.TrimSpace(req.Input.Workflow),
		RequestedBy:       principal.System("specialist:" + strings.TrimSpace(req.Input.Workflow)),
		TargetRunID:       targetRunID,
		TargetCommit:      strings.TrimSpace(req.Input.TargetCommit),
		TargetPullRequest: clonePullRequest(req.Input.TargetPullRequest),
	}
	key := specialistRunKey(req.Input, agent)
	hash := specialistRequestHash(createReq)
	if a.Creator == nil {
		return AnalysisOutcome{Step: failedStep(agent, "create-refused", "run creation is not configured")}, nil
	}
	created, err := a.Creator.Create(ctx, createReq, key, hash)
	if err != nil {
		var failure *runcreate.Failure
		if errors.As(err, &failure) {
			runID := strings.TrimSpace(failure.RunID)
			if runID == "" {
				runID = "create-refused"
			}
			return AnalysisOutcome{Step: failedStepWithRun(agent, runID, "run create refused: "+failure.Problem)}, nil
		}
		return AnalysisOutcome{}, err
	}
	run := created.Creation.Run
	runID := strings.TrimSpace(run.ID)
	if runID == "" {
		return AnalysisOutcome{Step: failedStep(agent, "create-refused", "run create returned no run id")}, nil
	}
	if !run.Status.Terminal() {
		if a.Runs == nil {
			return AnalysisOutcome{}, errors.New("specialist: run projection is not configured")
		}
		poll := a.PollInterval
		if poll <= 0 {
			poll = 2 * time.Second
		}
		for !run.Status.Terminal() {
			timer := time.NewTimer(poll)
			select {
			case <-ctx.Done():
				timer.Stop()
				return AnalysisOutcome{}, ctx.Err()
			case <-timer.C:
			}
			current, err := a.Runs.Get(ctx, runID)
			if err != nil {
				return AnalysisOutcome{}, fmt.Errorf("specialist: read analysis run %s: %w", runID, err)
			}
			run = current
		}
	}
	result := ""
	var raw []byte
	if run.Verification != nil {
		result = run.Verification.Result
		raw = append([]byte(nil), run.Verification.Findings...)
	}
	step := specialist.StepFromVerification(agent, runID, result, raw)
	if run.Status != runs.StatusSucceeded && step.Result == specialist.ResultPass {
		step.Result = specialist.ResultFail
		if strings.TrimSpace(step.Review) == "" {
			step.Review = "analysis run ended with status " + string(run.Status)
		} else {
			step.Review = clipText("analysis run ended with status "+string(run.Status)+": "+step.Review, specialist.MaxReviewRunes)
		}
	}
	return AnalysisOutcome{Step: step}, nil
}

// PublishResult validates, persists and optionally posts the stored result.
func (a *Activities) PublishResult(ctx context.Context, req PublishRequest) (PublishOutcome, error) {
	if a.Store == nil {
		return PublishOutcome{}, errors.New("specialist: result store is not configured")
	}
	cardKey := ""
	if !req.Input.Card.Ref().IsZero() {
		cardKey = req.Input.Card.Key()
	}
	record := specialist.Record{
		Workspace:         strings.TrimSpace(req.Input.Workspace),
		Workflow:          strings.TrimSpace(req.Input.Workflow),
		WorkflowVersion:   strings.TrimSpace(req.Input.WorkflowVersion),
		Trigger:           strings.TrimSpace(req.Input.Trigger),
		TriggerKey:        strings.TrimSpace(req.Input.TriggerKey),
		CardKey:           cardKey,
		Repository:        inputRepository(req.Input),
		PullRequestNumber: pullRequestNumber(req.Input.TargetPullRequest),
		HeadSHA:           strings.TrimSpace(req.Input.TargetCommit),
		Branch:            pullRequestBranch(req.Input.TargetPullRequest),
		OriginalRunID:     strings.TrimSpace(req.Input.TargetRunID),
		Result:            req.Result,
		CreatedAt:         a.now(),
	}
	put, err := a.Store.Put(ctx, record)
	if err != nil {
		return PublishOutcome{}, err
	}
	outcome := PublishOutcome{Record: put.Record}
	if a.Decisions != nil {
		if err := a.appendDecision(ctx, put.Record, req.Input); err != nil {
			return PublishOutcome{}, err
		}
	}
	if req.Input.Definition.Outputs.PRComment && put.Record.PullRequestNumber > 0 &&
		strings.TrimSpace(put.Record.Repository) != "" && a.PRComments != nil {
		marker := "specialist-result:" + put.Record.ID
		if err := a.PRComments.Comment(ctx, put.Record.Workspace, put.Record.Repository,
			put.Record.PullRequestNumber, specialist.RenderComment(put.Record), marker); err != nil {
			return outcome, err
		}
		outcome.PRCommented = true
	}
	return outcome, nil
}

func (a *Activities) appendDecision(ctx context.Context, record specialist.Record, in Input) error {
	occurred := record.CreatedAt
	if occurred.IsZero() {
		occurred = a.now()
	}
	p := principal.System("specialist:" + record.Workflow)
	_, err := a.Decisions.Append(ctx, ledger.Entry{
		// The card workflow records the card receipt under
		// specialist_result:<id>; the stored workflow result uses its own id so
		// the two append-only entries cannot conflict.
		ID:                "specialist_stored:" + record.ID,
		Kind:              "specialist_result",
		OccurredAt:        occurred,
		CardKey:           record.CardKey,
		CardProvider:      "github",
		CardProject:       in.Card.Project,
		CardItem:          in.Card.Item,
		PullRequestRepo:   record.Repository,
		PullRequestNumber: int64(record.PullRequestNumber),
		PullRequestURL:    pullURL(record.Repository, record.PullRequestNumber),
		ActorKind:         p.Kind,
		ActorID:           p.ID,
		ActorLogin:        p.Login,
		ActorType:         p.ActorType,
		ActorResolution:   p.Resolution,
		Outcome: map[string]any{
			"result_id": record.ID, "workflow": record.Workflow,
			"workflow_version": record.WorkflowVersion, "trigger": record.Trigger,
			"trigger_key": record.TriggerKey, "status": record.Status,
		},
		Why:              "specialist workflow result stored",
		SourceDeliveryID: "specialist-result:" + record.ID,
	})
	if err != nil {
		return fmt.Errorf("specialist: record result decision: %w", err)
	}
	return nil
}

// NotifyCard signals the card workflow with the result event. A closed card is
// not an error: the stored result and PR comment remain discoverable.
func (a *Activities) NotifyCard(ctx context.Context, req NotifyRequest) error {
	if a.Cards == nil {
		return nil
	}
	return a.Cards.NotifySpecialistResult(ctx, req.CardKey, req.Event)
}

func (a *Activities) now() time.Time {
	if a != nil && a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}

func failedStep(agent, runID, review string) specialist.Step {
	return failedStepWithRun(agent, runID, review)
}

func failedStepWithRun(agent, runID, review string) specialist.Step {
	return specialist.Step{
		Agent:  strings.TrimSpace(agent),
		RunID:  strings.TrimSpace(runID),
		Result: specialist.ResultFail,
		Review: clipText(review, specialist.MaxReviewRunes),
	}
}

func clipText(value string, limit int) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if limit > 0 && len(runes) > limit {
		return string(runes[:limit])
	}
	return value
}

func specialistRunKey(in Input, agent string) string {
	parts := []string{
		strings.TrimSpace(in.Workspace),
		strings.TrimSpace(in.Card.Key()),
		strings.TrimSpace(in.Workflow),
		strings.TrimSpace(in.WorkflowVersion),
		strings.TrimSpace(in.TriggerKey),
		strings.TrimSpace(in.TargetCommit),
		strings.TrimSpace(agent),
	}
	return "specialist/" + strings.Join(parts, "/")
}

func specialistRequestHash(req runcreate.Request) string {
	prURL := ""
	if req.TargetPullRequest != nil {
		prURL = req.TargetPullRequest.URL
	}
	budget := ""
	timeout := ""
	if req.BudgetUSD != nil {
		budget = fmt.Sprintf("%.6f", *req.BudgetUSD)
	}
	if req.TimeoutSeconds != nil {
		timeout = fmt.Sprintf("%d", *req.TimeoutSeconds)
	}
	parts := []string{
		req.WorkspaceID, req.Agent, req.Repository, req.Stage,
		req.TargetRunID, req.TargetCommit, prURL, budget, timeout,
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

func inputRepository(in Input) string {
	if repository := strings.ToLower(strings.TrimSpace(in.Repository)); repository != "" {
		return repository
	}
	return repositoryFromPullRequest(in.TargetPullRequest)
}

func repositoryFromPullRequest(pr *runs.PullRequest) string {
	if pr == nil {
		return ""
	}
	parsed, err := url.Parse(strings.TrimSpace(pr.URL))
	if err != nil || parsed.Host == "" {
		return ""
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return strings.ToLower(parts[0] + "/" + parts[1])
}

func pullRequestBranch(pr *runs.PullRequest) string {
	if pr == nil {
		return ""
	}
	return strings.TrimSpace(pr.Branch)
}

func pullRequestNumber(pr *runs.PullRequest) int {
	if pr == nil {
		return 0
	}
	return pr.Number
}

func clonePullRequest(pr *runs.PullRequest) *runs.PullRequest {
	if pr == nil {
		return nil
	}
	copied := *pr
	return &copied
}

func pullURL(repository string, number int) string {
	if repository == "" || number <= 0 {
		return ""
	}
	return "https://github.com/" + repository + "/pull/" + fmt.Sprintf("%d", number)
}
