package cardworkflow

import (
	"fmt"
	"strings"

	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/commentcmd"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
)

// handleIssueComment answers a signed issue-comment command. It never moves
// the card and never changes Gate: an answer records a question answer, not
// an approval, and a gate move never records an answer.
func handleIssueComment(
	ctx workflow.Context, state *CardState, in Input, event CardEvent, patches cardPatches,
) error {
	command, isCommand := commentcmd.ParseComment(event.CommentBody)
	if !isCommand {
		return nil
	}
	if !command.Valid {
		return refuseAnswerComment(ctx, state, in, event,
			"the /answer command is malformed: "+command.Problem+
				". Use `/answer <question-id> <option-id> [reason]`.")
	}
	index, pending := pendingQuestion(*state, command.QuestionID)
	if !pending {
		if questionByID(*state, command.QuestionID) != nil {
			return refuseAnswerComment(ctx, state, in, event,
				fmt.Sprintf("question %s was already answered, so this /answer was not recorded",
					command.QuestionID))
		}
		return refuseAnswerComment(ctx, state, in, event,
			fmt.Sprintf("no pending question named %s exists on this card, so this /answer was not recorded",
				command.QuestionID))
	}

	question := &state.Questions[index]
	option, ok := questionOption(question.Options, command.OptionID)
	if !ok {
		if question.AllowOther && command.OptionID == "other" {
			if strings.TrimSpace(command.Reason) == "" {
				return refuseAnswerComment(ctx, state, in, event,
					fmt.Sprintf("question %s allows `other`, but `other` requires a reason: use `/answer %s other <reason>`",
						question.ID, question.ID))
			}
			option = leaderturn.Option{ID: "other", Label: "Other"}
		} else {
			return refuseAnswerComment(ctx, state, in, event,
				fmt.Sprintf("question %s has no option %q, so this /answer was not recorded",
					question.ID, command.OptionID))
		}
	}

	principal := eventPrincipal(state, in, event)
	at := workflow.Now(ctx)
	answer := AnswerRecord{
		QuestionID: question.ID,
		OptionID:   option.ID,
		Reason:     command.Reason,
		Principal:  principal,
		CommentID:  event.CommentID,
		DeliveryID: event.DeliveryID,
		AnsweredAt: at,
	}
	question.Answer = &answer
	if state.WaitingQuestion == question.ID {
		state.WaitingQuestion = ""
	}

	recorded := RecordDecisionRequest{
		ID:         "answer:" + state.ClaimID + "/" + question.ID,
		Kind:       "answer_recorded",
		OccurredAt: at,
		Outcome: map[string]any{
			"question_id":   question.ID,
			"option_id":     option.ID,
			"option_label":  option.Label,
			"option_detail": option.Detail,
			"reason":        answer.Reason,
			"principal":     principal,
			"comment_id":    event.CommentID,
			"delivery_id":   event.DeliveryID,
		},
		Why:              "answered question " + question.ID + " with option " + option.ID,
		SourceDeliveryID: event.DeliveryID,
	}
	applyPrincipal(&recorded, principal)
	if err := recordCardDecision(ctx, state, in, recorded); err != nil {
		return err
	}
	if err := commentCard(ctx, state, in.Card,
		"answer:"+state.ClaimID+"/"+question.ID,
		renderAnswerConfirmation(question.ID, option, answer)); err != nil {
		return err
	}

	// The answer resumes the same stage's decision flow. The leader turn that
	// asked did not consume the stage's turn marker, so clearing it lets the
	// next turn read the recorded answer and decide again.
	if strings.TrimSpace(state.Stage) != "" {
		delete(state.LeaderTurns, stageScope(state.Stage, currentAttempt(*state)))
		if err := leaderStage(ctx, state, in, state.Stage, event); err != nil {
			return err
		}
		if state.WaitingQuestion == "" {
			return childrenStage(ctx, state, in, patches.childSettlement)
		}
	}
	return nil
}

// refuseAnswerComment posts the one fenced refusal a delivery gets. It records
// no answer and changes no state or ledger entry.
func refuseAnswerComment(
	ctx workflow.Context, state *CardState, in Input, event CardEvent, why string,
) error {
	return commentCard(ctx, state, in.Card, "answer-refuse:"+event.DeliveryID, why)
}

func questionByID(state CardState, id string) *QuestionRecord {
	for i := range state.Questions {
		if state.Questions[i].ID == id {
			return &state.Questions[i]
		}
	}
	return nil
}

func questionOption(options []leaderturn.Option, id string) (leaderturn.Option, bool) {
	for _, option := range options {
		if option.ID == id {
			return option, true
		}
	}
	return leaderturn.Option{}, false
}

// renderAnswerConfirmation names the chosen option, reason and member so the
// card thread shows what the next turn will read.
func renderAnswerConfirmation(questionID string, option leaderturn.Option, answer AnswerRecord) string {
	var body strings.Builder
	fmt.Fprintf(&body, "Recorded answer to question `%s`: `%s` — %s",
		questionID, option.ID, option.Label)
	if answer.Reason != "" {
		fmt.Fprintf(&body, "\n\nReason: %s", answer.Reason)
	}
	who := answer.Principal.Login
	if who == "" {
		who = answer.Principal.ID
	}
	if who != "" {
		fmt.Fprintf(&body, "\n\nAnswered by %s", who)
	}
	if answer.Principal.ID != "" && answer.Principal.ID != who {
		fmt.Fprintf(&body, " (%s)", answer.Principal.ID)
	}
	body.WriteString(".\n\nThis records an answer only: it does not approve any gate or move the card.")
	return body.String()
}
