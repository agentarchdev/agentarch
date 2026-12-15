package leaderturn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/principal"
)

// Credential and budget constants for one turn.
const (
	// DefaultTurnBudgetUSD is the most one leader turn may spend. It is a
	// platform constant rather than a workspace setting because a leader turn
	// has no run record to budget against: the card's declared budget bounds
	// the card, and this bounds one turn of it.
	DefaultTurnBudgetUSD = 0.05
	// SpendReadTimeout bounds the bookkeeping read that prices a turn. A slow
	// spend log must not hold a turn open: the record says the spend is unknown
	// and the turn keeps its decision.
	SpendReadTimeout = 5 * time.Second
	// SpendReadAttempts and SpendReadInterval space the bookkeeping read out
	// while the proxy writes the spend row, all inside SpendReadTimeout.
	SpendReadAttempts = 3
	SpendReadInterval = 200 * time.Millisecond
	// TurnKeyLifetime bounds the ephemeral key's life. The call has its own
	// timeout; this exists so a worker that dies mid-turn cannot leave a usable
	// key behind.
	TurnKeyLifetime = 5 * time.Minute
)

// Where a turn's priced spend came from.
const (
	// SpendSourceKey is the key's own running total, which answers once the
	// proxy has booked the call.
	SpendSourceKey = "key"
	// SpendSourceLog is the spend log row for the request, read when the key's
	// total had not caught up.
	SpendSourceLog = "spend_log"
)

// ErrNoBudget reports a card that has spent its leader budget. It is a refused
// turn, not a failure: nothing is broken, there is simply nothing left to spend.
var ErrNoBudget = errors.New("leaderturn: the card has no budget left for a turn")

// BoardFor resolves a workspace's board. The turn carries no board credential;
// the control plane hands it the adapter it already knows how to build.
type BoardFor func(ctx context.Context, workspace string) (board.Board, error)

// LeaderConfig is the pinned leader agent: which model answers, and the
// workspace prompt that came with it. It travels from the card's pinned
// snapshot, so a publish mid-card cannot change who plans it.
type LeaderConfig struct {
	Agent        string
	Model        string
	Instructions string
}

// TurnRequest is everything one turn needs. It is assembled by the card
// workflow from its own bounded state, so the activity reads nothing it was not
// given except the card text and the gateway.
type TurnRequest struct {
	Workspace     string
	Project       string
	Item          string
	Column        string
	Actor         string
	ClaimID       string
	Generation    int
	PolicyVersion string
	// TurnNumber is the card's 1-based turn counter, used for the key alias.
	TurnNumber int
	Leader     LeaderConfig
	Roster     []Role
	Limits     Limits
	Budget     Budget
	Plan       *Plan
	Decisions  []string
	Notebook   []string
	// Lessons is the pinned snapshot's lesson list. Stage, Policy and Now are
	// the selection inputs the card workflow pins for this turn.
	Lessons []lesson.Lesson
	Stage   string
	Policy  lesson.Policy
	Now     time.Time
	// PriorAnswers are the card's answered questions, oldest first.
	PriorAnswers []PriorAnswer
	// RequestedBy is the principal that asked for this turn's work, used for
	// LiteLLM spend attribution: the member id when known, else the workspace.
	RequestedBy principal.Principal
}

// Failure kinds a completed turn can report. They are values, not Go errors,
// because the spend of a failed turn still has to reach the card's record.
const (
	// FailureNone is a turn that produced a decision.
	FailureNone = ""
	// FailureNoBudget is a turn refused before it called anything.
	FailureNoBudget = "no_budget"
	// FailureBoard is a turn that could not read the card.
	FailureBoard = "board"
	// FailureKeys is a turn that could not mint or use its key.
	FailureKeys = "keys"
	// FailureModel is a turn whose model call failed.
	FailureModel = "model"
)

// TurnResult is what the workflow records. A turn that failed still reports its
// spend, so an unreadable plan never hides a billable call.
type TurnResult struct {
	Decision      Decision
	BriefDigest   string
	Lessons       []lesson.LessonRef
	LessonsDigest string
	Model         string
	KeyAlias      string
	SpendUSD      float64
	SpendKnown    bool
	KeyRevoked    bool
	// SpendSource says where the priced figure came from: the key's own total,
	// or the proxy's spend log once it booked the request.
	SpendSource string
	// RequestID is the proxy's id for the call. A turn whose spend is not
	// known yet is priced later by this id.
	RequestID string
	// Failure is FailureNone or one of the kinds above; Detail says why in a
	// sentence a person can read in the card's turn log.
	Failure string
	Detail  string
	// Tokens are what the provider reported, recorded next to the spend.
	PromptTokens     int
	CompletionTokens int
}

// Turn is the leader-turn activity body: one card read, one key, one model
// call, and the key's removal.
type Turn struct {
	Model  *Model
	Keys   litellm.Client
	Boards BoardFor
	Logger *slog.Logger
	// CapUSD overrides DefaultTurnBudgetUSD. Zero uses the default.
	CapUSD float64
}

// Run performs one turn. It returns a Go error only for a programming
// misconfiguration: everything that can go wrong with a card, a board, a key or
// a model is reported in TurnResult.Failure, because the workflow must record
// the spend either way and a retry must not mint a second key.
func (t *Turn) Run(ctx context.Context, req TurnRequest) (TurnResult, error) {
	if t == nil || t.Model == nil {
		return TurnResult{}, errors.New("leaderturn: no model configured")
	}
	result := TurnResult{Model: req.Leader.Model}
	if req.Leader.Model == "" {
		result.Failure = FailureModel
		result.Detail = "the card pinned no leader model, so there is nothing to call"
		return result, nil
	}

	capUSD := t.CapUSD
	if capUSD <= 0 {
		capUSD = DefaultTurnBudgetUSD
	}
	if req.Budget.RemainingUSD < capUSD {
		capUSD = req.Budget.RemainingUSD
	}
	if capUSD <= 0 {
		result.Failure = FailureNoBudget
		result.Detail = fmt.Sprintf(
			"the card has spent $%.4f of its $%.4f budget, so this turn was not started",
			req.Budget.SpentUSD, req.Budget.CapUSD)
		return result, nil
	}

	card, err := t.readCard(ctx, req)
	if err != nil {
		result.Failure = FailureBoard
		result.Detail = cut(err.Error(), MaxReasonChars)
		return result, nil
	}

	stage := req.Stage
	if stage == "" {
		stage = req.Column
	}
	brief := NewBrief(BriefInput{
		Charter: Charter{
			Workspace:     req.Workspace,
			Stage:         req.Column,
			PolicyVersion: req.PolicyVersion,
			ClaimID:       req.ClaimID,
			Generation:    req.Generation,
		},
		Card: Card{
			Title:  card.Title,
			Body:   card.Body,
			URL:    card.URL,
			Column: req.Column,
			Actor:  req.Actor,
		},
		Plan:         req.Plan,
		Roster:       req.Roster,
		Limits:       req.Limits,
		Budget:       req.Budget,
		Decisions:    req.Decisions,
		Notebook:     req.Notebook,
		PriorAnswers: req.PriorAnswers,
		Lessons:      req.Lessons,
		Role:         lesson.RoleLeader,
		Stage:        stage,
		Now:          req.Now,
		Policy:       req.Policy,
		Logger:       t.Logger,
	})
	result.BriefDigest = digestOf(brief)
	result.Lessons = briefRefs(brief.Lessons)
	result.LessonsDigest = lessonsDigest(brief.Lessons)

	if t.Keys == nil {
		result.Failure = FailureKeys
		result.Detail = "the control plane has no key client, so the turn could not pay for a model call"
		return result, nil
	}
	alias := KeyAlias(req.ClaimID, req.TurnNumber)
	generated, err := t.Keys.Generate(ctx, litellm.GenerateRequest{
		Alias:     alias,
		UserID:    req.RequestedBy.UserID(req.Workspace),
		Models:    []string{req.Leader.Model},
		MaxBudget: capUSD,
		Duration:  TurnKeyLifetime,
		Metadata: map[string]string{
			"claim_id":      req.ClaimID,
			"workspace":     req.Workspace,
			"card_item":     req.Item,
			"leader":        req.Leader.Agent,
			"turn":          strconv.Itoa(req.TurnNumber),
			"prior_answers": strconv.Itoa(len(req.PriorAnswers)),
		},
	})
	if err != nil {
		result.Failure = FailureKeys
		result.Detail = cut(fmt.Sprintf("could not mint the turn key: %v", err), MaxReasonChars)
		return result, nil
	}
	result.KeyAlias = alias

	decision, usage, callErr := t.Model.Decide(
		ctx, brief, req.Leader.Model, req.Leader.Instructions, generated.Key)
	result.PromptTokens = usage.PromptTokens
	result.CompletionTokens = usage.CompletionTokens

	// Spend and revoke are read on a context that survives a cancelled request:
	// a person closing the tab must not leave an unreported key behind.
	cleanup := context.WithoutCancel(ctx)
	if info, err := t.Keys.Info(cleanup, generated.Key); err != nil {
		if t.Logger != nil {
			t.Logger.Warn("leader turn could not read its key spend",
				"claim_id", req.ClaimID, "alias", alias, "error", err)
		}
	} else if info.Spend > 0 {
		result.SpendUSD = info.Spend
		result.SpendKnown = true
		result.SpendSource = SpendSourceKey
	}
	// A zero here is the proxy not having priced the call yet, not a free
	// call: LiteLLM books spend after the request completes. The record keeps
	// the tokens and says the spend is unknown rather than claiming a cost of
	// nothing, then tries the spend log, which prices the request by id.
	if !result.SpendKnown {
		result.SpendUSD, result.SpendKnown, result.SpendSource = t.pricedSpend(cleanup, req, usage.RequestID, alias)
	}
	result.RequestID = usage.RequestID
	if err := t.Keys.Delete(cleanup, generated.Key); err != nil {
		// The key is capped at this turn's budget and expires with TTL, so a
		// failed revoke is a logged warning with a bounded cost, not a failure
		// that loses the decision.
		if t.Logger != nil {
			t.Logger.Warn("leader turn could not revoke its key",
				"claim_id", req.ClaimID, "alias", alias, "error", err)
		}
	} else {
		result.KeyRevoked = true
	}

	if callErr != nil {
		result.Failure = FailureModel
		result.Detail = cut(callErr.Error(), MaxReasonChars)
		return result, nil
	}
	result.Decision = decision
	return result, nil
}

// pricedSpend reads what the proxy booked for this request. It is bookkeeping:
// a spend log that is slow, unreachable or not yet written leaves the record
// saying the spend is unknown, and never fails the turn.
//
// The proxy books a request a moment after the completion returns, so the read
// waits for the row instead of taking the first miss for an answer.
func (t *Turn) pricedSpend(
	ctx context.Context, req TurnRequest, requestID, alias string,
) (float64, bool, string) {
	if t.Keys == nil || requestID == "" {
		return 0, false, ""
	}
	readCtx, cancel := context.WithTimeout(ctx, SpendReadTimeout)
	defer cancel()
	send := litellm.SpendRequest{RequestID: requestID}
	for attempt := 1; ; attempt++ {
		record, err := t.Keys.Spend(readCtx, send)
		if err != nil {
			// A spend log that answers with an error is not going to answer
			// with a price; waiting again only holds the turn open.
			if t.Logger != nil {
				t.Logger.Warn("leader turn could not read its priced spend",
					"claim_id", req.ClaimID, "alias", alias, "request_id", requestID, "error", err)
			}
			return 0, false, ""
		}
		if record.Found {
			return record.USD, true, SpendSourceLog
		}
		if attempt >= SpendReadAttempts {
			return 0, false, ""
		}
		select {
		case <-readCtx.Done():
			return 0, false, ""
		case <-time.After(SpendReadInterval):
		}
	}
}

// readCard reads the text the plan is made from. The read is required: a plan
// written without the card would be a guess, and the turn would spend money to
// produce it.
func (t *Turn) readCard(ctx context.Context, req TurnRequest) (board.Card, error) {
	if t.Boards == nil {
		return board.Card{}, errors.New("leaderturn: the control plane has no board resolver")
	}
	adapter, err := t.Boards(ctx, req.Workspace)
	if err != nil {
		return board.Card{}, fmt.Errorf("leaderturn: resolve the board: %w", err)
	}
	if adapter == nil {
		return board.Card{}, errors.New("leaderturn: the workspace has no board")
	}
	reader, ok := adapter.(board.CardReader)
	if !ok {
		return board.Card{}, errors.New("leaderturn: the board cannot read a card")
	}
	return reader.ReadCard(ctx, board.ItemRef{Board: req.Project, Item: req.Item})
}

// KeyAlias names one turn's key. The claim pins the card and the turn number
// pins the turn, so an operator reading LiteLLM's spend can say which card and
// which turn a key belonged to.
func KeyAlias(claimID string, turnNumber int) string {
	return "leader-" + claimID + "-t" + strconv.Itoa(turnNumber)
}

// digestOf is a stable digest of the brief, recorded so a person can tell two
// turns of one card apart without storing what the model read.
func digestOf(brief Brief) string {
	payload, err := json.Marshal(brief)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])[:16]
}

// briefRefs extracts the traceability references from the selected brief
// lessons in selection order.
func briefRefs(lessons []BriefLesson) []lesson.LessonRef {
	if len(lessons) == 0 {
		return nil
	}
	refs := make([]lesson.LessonRef, 0, len(lessons))
	for _, item := range lessons {
		refs = append(refs, item.Ref())
	}
	return refs
}

// lessonsDigest is a stable digest of the selected lessons and their text. It
// is empty when the brief cited none, so a turn records no citation digest
// when it had no lessons.
func lessonsDigest(lessons []BriefLesson) string {
	if len(lessons) == 0 {
		return ""
	}
	payload, err := json.Marshal(lessons)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])[:16]
}
