package cardworkflow

import (
	"fmt"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/lesson"
)

// leaderTurnTimeout bounds one leader turn: the card read, one model call and
// the key's removal. It is longer than the board timeout because a model call
// is slower, and it is a single attempt, so it bounds the whole turn.
const leaderTurnTimeout = 3 * time.Minute

// Pricing one turn after the fact. The proxy writes a call's spend row a few
// seconds after it answers, so the stage waits out the settle delay and the
// activity then waits for the row inside its own timeout. Both bounds exist so
// a spend log that never answers costs a bounded pause and nothing else.
const (
	spendSettleDelay = 10 * time.Second
	priceAttempts    = 5
	priceInterval    = time.Second
	priceTurnTimeout = 30 * time.Second
)

// leaderStage runs one leader turn for a column.
//
// The stage calls exactly one activity and validates what comes back before
// anything is written. A refused or failed turn is recorded and the card keeps
// its plan: the board is never written from an unvalidated decision, which is
// the failure this stage exists to prevent.
func leaderStage(
	ctx workflow.Context, state *CardState, in Input, column string, event CardEvent,
) error {
	attempt := currentAttempt(*state)
	if _, ran := attemptCount(state.LeaderTurns, column, attempt); ran {
		// One stage runs one leader turn, the same way one stage starts one
		// run. A second event in the same column is a duplicate move.
		return nil
	}

	turn := TurnRecord{
		Version: state.TurnCount + 1,
		Stage:   column,
		At:      workflow.Now(ctx),
	}
	budget := leaderBudget(*state, in)

	turnCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: leaderTurnTimeout,
		// A single attempt: a turn that fails is recorded with its spend, and a
		// retry would mint a second key and pay twice for one decision.
		RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 1},
	})
	request := leaderturn.TurnRequest{
		Workspace:     in.Card.Workspace,
		Project:       in.Card.Project,
		Item:          in.Card.Item,
		Column:        column,
		Actor:         event.Actor,
		ClaimID:       state.ClaimID,
		Generation:    state.Generation,
		PolicyVersion: state.PolicyVersion,
		TurnNumber:    turn.Version,
		Leader: leaderturn.LeaderConfig{
			Agent:        in.Leader.Agent,
			Model:        in.Leader.Model,
			Instructions: in.Leader.Instructions,
		},
		Roster:       roster(in.Squad),
		Limits:       limits(in.Squad),
		Budget:       budget,
		Plan:         state.Plan,
		Decisions:    decisionLog(*state),
		Notebook:     state.Notebook,
		Lessons:      in.Lessons,
		Stage:        column,
		Policy:       in.Policy.LessonPolicy(),
		Now:          workflow.Now(ctx),
		PriorAnswers: priorAnswers(*state),
		RequestedBy:  state.RequestedBy,
	}

	var result leaderturn.TurnResult
	err := workflow.ExecuteActivity(turnCtx, (*Activities).LeaderTurn, request).Get(turnCtx, &result)
	turn.Model = result.Model
	turn.KeyAlias = result.KeyAlias
	turn.KeyRevoked = result.KeyRevoked
	turn.SpendUSD = result.SpendUSD
	turn.SpendKnown = result.SpendKnown
	turn.SpendSource = result.SpendSource
	turn.PromptTokens = result.PromptTokens
	turn.CompletionTokens = result.CompletionTokens
	turn.BriefDigest = result.BriefDigest
	turn.Lessons = append([]lesson.LessonRef(nil), result.Lessons...)
	turn.LessonsDigest = result.LessonsDigest
	turn.Kind = result.Decision.Kind
	// A zero reading from the key is the proxy not having priced the call yet,
	// not a free call. The priced row appears a few seconds later, so the stage
	// waits it out and reads it here, before the record is written. This is the
	// only thing pricing decides: a read that fails leaves the turn saying its
	// price is not known yet.
	if !result.SpendKnown && result.RequestID != "" {
		if usd, ok := priceTurn(ctx, result.RequestID, result.KeyAlias, state.ClaimID); ok {
			result.SpendUSD = usd
			result.SpendKnown = true
			result.SpendSource = leaderturn.SpendSourceLog
			turn.SpendUSD = usd
			turn.SpendKnown = true
			turn.SpendSource = leaderturn.SpendSourceLog
		}
	}
	// Spend is recorded before anything can refuse the decision: the call was
	// made either way, and an unbilled leader turn is the cost nobody sees.
	state.LeaderSpendUSD += result.SpendUSD
	state.TurnCount = turn.Version

	if err != nil {
		turn.Outcome = TurnFailed
		turn.Reason = cutText(err.Error(), leaderturn.MaxReasonChars)
		appendLeaderTurn(ctx, state, in, turn, event)
		// A failed turn is retryable: the next event in this stage runs
		// another one, which is why the column is not marked as turned.
		return nil
	}
	if result.Failure != leaderturn.FailureNone {
		turn.Outcome = TurnFailed
		if result.Failure == leaderturn.FailureNoBudget {
			turn.Outcome = TurnRefused
		}
		turn.Reason = cutText(result.Detail, leaderturn.MaxReasonChars)
		appendLeaderTurn(ctx, state, in, turn, event)
		return nil
	}

	// The turn's own spend is gone, so the plan is judged against what is left.
	spent := budget.SpentUSD + result.SpendUSD
	policy := leaderturn.Policy{
		Roster:  request.Roster,
		Columns: columnSet(in),
		Actions: actionSet(in),
		Limits:  request.Limits,
		Budget: leaderturn.Budget{
			CapUSD:   budget.CapUSD,
			SpentUSD: spent + committedUSD(*state),
			// The plan is judged against what children already committed, not
			// only against leader spend: a live reservation and a charged child
			// are both unavailable to a new plan.
			RemainingUSD: budget.CapUSD - spent - committedUSD(*state),
		},
	}
	plan, findings := leaderturn.Validate(result.Decision, policy)
	if len(findings) > 0 {
		turn.Outcome = TurnRefused
		turn.Reason = cutText(strings.Join(findings, "; "), leaderturn.MaxReasonChars)
		appendLeaderTurn(ctx, state, in, turn, event)
		state.LeaderTurns[stageScope(column, attempt)] = 0
		return nil
	}
	if result.Decision.Kind == leaderturn.KindAsk {
		return askStage(ctx, state, in, column, attempt, event, &turn, result.Decision)
	}
	if result.Decision.Kind != leaderturn.KindPlan {
		turn.Outcome = TurnNoop
		turn.Reason = cutText(result.Decision.Reason, leaderturn.MaxReasonChars)
		appendLeaderTurn(ctx, state, in, turn, event)
		state.LeaderTurns[stageScope(column, attempt)] = 0
		return nil
	}

	version := state.PlanVersion + 1
	plan.Version = version
	plan.ID = fmt.Sprintf("%s/plan/v%d", state.ClaimID, version)
	plan.SourceTurn = fmt.Sprintf("%s/turn-%d", state.ClaimID, turn.Version)
	state.Plan = &plan
	state.PlanVersion = version
	state.LeaderTurns[stageScope(column, attempt)] = version
	turn.Outcome = TurnApplied
	turn.PlanVersion = version
	turn.Reason = cutText(result.Decision.Reason, leaderturn.MaxReasonChars)

	// The comment is a mirror, so a board that refuses it does not fail the
	// turn: the plan is already the card's record, and the next person can
	// read it in the query.
	mirrorCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: activityTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumAttempts:    activityRetries,
		},
	})
	var mirrored MirrorPlanResult
	claimID, fencingToken := claimFence(state)
	mirrorErr := workflow.ExecuteActivity(mirrorCtx, (*Activities).MirrorPlan, MirrorPlanRequest{
		Card:         in.Card,
		Plan:         plan,
		Marker:       leaderturn.Marker(state.ClaimID, version),
		ClaimID:      claimID,
		FencingToken: fencingToken,
		Spend: leaderturn.Spend{
			Model:            result.Model,
			USD:              result.SpendUSD,
			Known:            result.SpendKnown,
			KeyAlias:         result.KeyAlias,
			PromptTokens:     result.PromptTokens,
			CompletionTokens: result.CompletionTokens,
		},
	}).Get(mirrorCtx, &mirrored)
	switch {
	case mirrorErr != nil:
		turn.Mirror = MirrorFailed
		turn.MirrorNote = cutText(mirrorErr.Error(), leaderturn.MaxReasonChars)
	case mirrored.Outcome == "":
		turn.Mirror = MirrorFailed
		turn.MirrorNote = "the mirror activity returned no outcome"
	default:
		turn.Mirror = mirrored.Outcome
		turn.MirrorNote = cutText(mirrored.Detail, leaderturn.MaxReasonChars)
	}
	appendLeaderTurn(ctx, state, in, turn, event)
	return nil
}

// askStage records one validated ask question, posts its fenced question
// comment, records the question_asked decision and parks the card on
// WaitingQuestion. It starts no pod or run and never touches Gate.
func askStage(
	ctx workflow.Context, state *CardState, in Input, column string, attempt int,
	event CardEvent, turn *TurnRecord, decision leaderturn.Decision,
) error {
	question := *decision.Question
	question.ID = fmt.Sprintf("q-%d", turn.Version)
	options := append([]leaderturn.Option(nil), question.Options...)
	question.Options = options
	state.WaitingQuestion = question.ID
	appendQuestion(state, QuestionRecord{
		ID:         question.ID,
		Prompt:     question.Prompt,
		Options:    options,
		AllowOther: question.AllowOther,
		AskedBy:    "leader",
		AskedTurn:  turn.Version,
	})
	state.LeaderTurns[stageScope(column, attempt)] = turn.Version
	turn.Outcome = TurnAsked
	turn.QuestionID = question.ID
	turn.Reason = cutText(decision.Reason, leaderturn.MaxReasonChars)
	appendLeaderTurn(ctx, state, in, *turn, event)

	body := renderQuestionComment(question)
	if err := commentCard(ctx, state, in.Card, "question:"+state.ClaimID+"/"+question.ID, body); err != nil {
		return err
	}
	recorded := RecordDecisionRequest{
		ID:         "question:" + state.ClaimID + "/" + question.ID,
		Kind:       "question_asked",
		OccurredAt: workflow.Now(ctx),
		Outcome: map[string]any{
			"question_id": question.ID,
			"prompt":      question.Prompt,
			"options":     options,
			"allow_other": question.AllowOther,
			"asked_turn":  turn.Version,
			"asked_by":    "leader",
		},
		Why:              cutText(decision.Reason, leaderturn.MaxReasonChars),
		SourceDeliveryID: event.DeliveryID,
		SourceTurnID:     fmt.Sprintf("%s/turn-%d", state.ClaimID, turn.Version),
	}
	applyPrincipal(&recorded, eventPrincipal(state, in, event))
	return recordCardDecision(ctx, state, in, recorded)
}

// renderQuestionComment lists a question and its ordered options as a card
// comment a person can answer with /answer.
func renderQuestionComment(question leaderturn.Question) string {
	var body strings.Builder
	fmt.Fprintf(&body, "### Question %s\n\n%s\n\n", question.ID, question.Prompt)
	body.WriteString("Options:\n")
	for _, option := range question.Options {
		if option.Detail != "" {
			fmt.Fprintf(&body, "- `%s` — %s: %s\n", option.ID, option.Label, option.Detail)
		} else {
			fmt.Fprintf(&body, "- `%s` — %s\n", option.ID, option.Label)
		}
	}
	fmt.Fprintf(&body, "\nReply with `/answer %s <option-id> [reason]`.\n", question.ID)
	if question.AllowOther {
		fmt.Fprintf(&body, "\nYou may also choose `other` with a required reason: `/answer %s other <reason>`.\n", question.ID)
	}
	return body.String()
}

// priorAnswers returns the card's answered questions oldest first, reduced to
// what the next leader turn's brief needs.
func priorAnswers(state CardState) []leaderturn.PriorAnswer {
	answers := make([]leaderturn.PriorAnswer, 0, len(state.Questions))
	for _, question := range state.Questions {
		if question.Answer == nil {
			continue
		}
		label := ""
		for _, option := range question.Options {
			if option.ID == question.Answer.OptionID {
				label = option.Label
				break
			}
		}
		actor := question.Answer.Principal.Login
		if actor == "" {
			actor = question.Answer.Principal.ID
		}
		answers = append(answers, leaderturn.PriorAnswer{
			QuestionID:  question.ID,
			Prompt:      question.Prompt,
			OptionID:    question.Answer.OptionID,
			OptionLabel: label,
			Reason:      question.Answer.Reason,
			Actor:       actor,
		})
	}
	return answers
}

// priceTurn waits for the proxy to book one call and reads what it booked. It
// reports false for every kind of trouble, because a price is bookkeeping: the
// turn keeps its decision and its tokens, and the record says the spend is not
// known yet.
func priceTurn(ctx workflow.Context, requestID, alias, claimID string) (float64, bool) {
	if err := workflow.Sleep(ctx, spendSettleDelay); err != nil {
		return 0, false
	}
	priceCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: priceTurnTimeout,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
	})
	var priced PriceTurnResult
	err := workflow.ExecuteActivity(priceCtx, (*Activities).PriceTurn, PriceTurnRequest{
		RequestID: requestID,
		Alias:     alias,
		ClaimID:   claimID,
	}).Get(priceCtx, &priced)
	if err != nil || !priced.Found {
		return 0, false
	}
	return priced.USD, true
}

// leaderBudget is what a card may spend on leader turns. A declared workspace
// budget bounds the card; without one the bound is the decision log's depth,
// because a card can run at most MaxTurns turns. Either way the number is a
// cap a person can read off the turn record.
//
// The remainder subtracts everything the card has committed, not only what
// leader turns spent: a live child's reservation and a finished child's charge
// are money this card can no longer use. The turn's own key is minted from this
// remainder, so the pre-turn view and the post-turn plan policy have to agree,
// or a turn could be granted budget a child already holds.
func leaderBudget(state CardState, in Input) leaderturn.Budget {
	capUSD := cardCap(in)
	remaining := capUSD - state.LeaderSpendUSD - committedUSD(state)
	if remaining < 0 {
		remaining = 0
	}
	return leaderturn.Budget{
		CapUSD:       capUSD,
		SpentUSD:     state.LeaderSpendUSD,
		RemainingUSD: remaining,
	}
}

// roster is the squad's roles as the brief and the validator see them.
func roster(squad factory.Squad) []leaderturn.Role {
	roles := make([]leaderturn.Role, 0, len(squad.Members))
	for _, member := range squad.Members {
		roles = append(roles, leaderturn.Role{Role: member.Role, Agent: member.Agent})
	}
	return roles
}

// limits are the squad's declared caps, which the platform ceiling clamps.
func limits(squad factory.Squad) leaderturn.Limits {
	return leaderturn.Limits{
		MaxChildren: squad.Limits.MaxChildren,
		MaxDepth:    squad.Limits.MaxDepth,
		BudgetUSD:   squad.Limits.BudgetUSD,
	}
}

// columnSet is every column the squad configures, which is what a task's target
// stage is checked against.
func columnSet(in Input) map[string]bool {
	columns := make(map[string]bool, len(in.Columns))
	for name := range in.Columns {
		columns[name] = true
	}
	return columns
}

// actionSet is what each column hands the card to. A plan task may only name a
// column an agent serves, so the validator needs the action, not just the name.
func actionSet(in Input) map[string]string {
	actions := make(map[string]string, len(in.Columns))
	for name, column := range in.Columns {
		actions[name] = column.Stage.Action
	}
	return actions
}

// decisionLog is the brief's view of recent turns: one line each, newest last.
func decisionLog(state CardState) []string {
	log := make([]string, 0, len(state.Turns))
	for _, turn := range state.Turns {
		line := fmt.Sprintf("turn %d %s", turn.Version, turn.Outcome)
		if turn.Kind != "" {
			line += " (" + turn.Kind + ")"
		}
		if turn.Reason != "" {
			line += ": " + turn.Reason
		}
		log = append(log, line)
	}
	return log
}

// planContextForRun extracts the bounded plan context a started run records in
// its metadata from P3. The summary and task titles come from the card's plan,
// and the digest and reason from its newest turn. Every field is bounded before
// it leaves the workflow.
func planContextForRun(state CardState) (planSummary string, taskTitles []string, briefDigest, turnReason string) {
	if state.Plan != nil {
		planSummary = cutText(state.Plan.Summary, leaderturn.MaxSummaryChars)
		for _, task := range state.Plan.Tasks {
			if len(taskTitles) >= leaderturn.MaxBriefedTasks {
				break
			}
			taskTitles = append(taskTitles, cutText(task.Title, leaderturn.MaxTaskTitleChars))
		}
	}
	if len(state.Turns) > 0 {
		last := state.Turns[len(state.Turns)-1]
		briefDigest = cutText(last.BriefDigest, 64)
		turnReason = cutText(last.Reason, leaderturn.MaxReasonChars)
	}
	return planSummary, taskTitles, briefDigest, turnReason
}

// cutText bounds a recorded reason. It is a rune-safe cut, so a message with
// non-ASCII text does not end in a broken character.
func cutText(s string, max int) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if max <= 0 || len(runes) <= max {
		return s
	}
	return strings.TrimSpace(string(runes[:max])) + "…"
}

// appendLeaderTurn records the turn and, on cards with the spend patch, one
// ledger entry carrying its priced spend. The turn itself stays in state; the
// ledger entry is what the read-only cost report aggregates.
func appendLeaderTurn(ctx workflow.Context, state *CardState, in Input, turn TurnRecord, event CardEvent) {
	appendTurn(state, turn)
	if state == nil || state.LeaderSpendPatch != 1 || state.ClaimPatch != 1 || turn.Outcome == "" {
		return
	}
	recorded := RecordDecisionRequest{
		ID:         fmt.Sprintf("leader-turn:%s:%d", state.ClaimID, turn.Version),
		Kind:       "leader_turn_recorded",
		OccurredAt: turn.At,
		Outcome: map[string]any{
			"turn":         turn.Version,
			"stage":        turn.Stage,
			"outcome":      turn.Outcome,
			"spend_usd":    turn.SpendUSD,
			"spend_known":  turn.SpendKnown,
			"spend_source": turn.SpendSource,
			"model":        turn.Model,
		},
		SourceDeliveryID: event.DeliveryID,
		SourceTurnID:     fmt.Sprintf("%s/turn-%d", state.ClaimID, turn.Version),
	}
	if err := recordCardDecision(ctx, state, in, recorded); err != nil {
		workflow.GetLogger(ctx).Warn("record leader turn spend", "error", err)
	}
}
