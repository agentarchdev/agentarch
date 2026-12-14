package lessonturn

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/boardconfig"
	"github.com/agentarchdev/agentarch/internal/runmeta"
)

// ReasonlessMessage is the exact card comment for a rejection with no human
// reason. It tells the reviewer how to opt in next time.
const ReasonlessMessage = "This card was moved back without a reason, so no lesson was recorded.\n" +
	"Add a comment or a review that says what was wrong; the next rejection can teach the squad."

// MarkerPrefix scopes the hidden marker that makes the reasonless comment
// idempotent on the board.
const MarkerPrefix = "agentarch-rejection:"

// Reasonless comment outcomes.
const (
	NotifyPosted         = "posted"
	NotifySkippedDraft   = "skipped_draft"
	NotifySkippedNoBoard = "skipped_no_board"
	NotifySkippedNoCard  = "skipped_no_card"
)

// ReasonlessMarker is the marker the board adapter de-duplicates on.
func ReasonlessMarker(rejectionID string) string {
	return MarkerPrefix + strings.TrimSpace(rejectionID)
}

// ReasonlessBody is the message plus the hidden marker. The marker must be in
// the body because the board confirms a comment by finding the marker on
// read-back.
func ReasonlessBody(rejectionID string) string {
	return ReasonlessMessage + "\n\n<!-- " + ReasonlessMarker(rejectionID) + " -->"
}

// ReasonlessRequest names the card to comment on. It is used only after the
// reasonless rejection record has been written.
type ReasonlessRequest struct {
	RejectionID string          `json:"rejection_id"`
	Workspace   string          `json:"workspace"`
	Card        runmeta.CardRef `json:"card,omitempty"`
}

// ReasonlessResult reports whether the comment was posted or deliberately
// skipped (a draft card or a workspace with no board).
type ReasonlessResult struct {
	Outcome string `json:"outcome"`
	Detail  string `json:"detail,omitempty"`
}

// CommentReasonless posts the one reasonless card comment. The board adapter
// de-duplicates on the rejection marker, so a retried activity or a replayed
// workflow posts no second comment. A draft card or a workspace with no board
// is a stated skip, not a failure.
func (a *Activities) CommentReasonless(ctx context.Context, req ReasonlessRequest) (ReasonlessResult, error) {
	id := strings.TrimSpace(req.RejectionID)
	if id == "" {
		return ReasonlessResult{}, errors.New("lessonturn: reasonless comment needs a rejection id")
	}
	card := req.Card
	if strings.TrimSpace(card.Project) == "" || strings.TrimSpace(card.Item) == "" {
		return ReasonlessResult{
			Outcome: NotifySkippedNoCard,
			Detail:  "the run has no card reference to comment on",
		}, nil
	}
	if provider := strings.TrimSpace(card.Provider); provider != "" && !strings.EqualFold(provider, "github") {
		return ReasonlessResult{
			Outcome: NotifySkippedNoCard,
			Detail:  fmt.Sprintf("card provider %q has no comment path", provider),
		}, nil
	}
	if a == nil || a.Boards == nil {
		return ReasonlessResult{
			Outcome: NotifySkippedNoBoard,
			Detail:  "the workspace has no board resolver",
		}, nil
	}
	adapter, err := a.Boards(ctx, req.Workspace)
	if err != nil {
		if errors.Is(err, boardconfig.ErrNotConfigured) {
			return ReasonlessResult{
				Outcome: NotifySkippedNoBoard,
				Detail:  "the workspace has no board configured",
			}, nil
		}
		return ReasonlessResult{}, err
	}
	if adapter == nil {
		return ReasonlessResult{
			Outcome: NotifySkippedNoBoard,
			Detail:  "the workspace has no board",
		}, nil
	}

	ref := board.ItemRef{Board: strings.TrimSpace(card.Project), Item: strings.TrimSpace(card.Item)}
	item, err := adapter.Read(ctx, ref)
	if err != nil {
		if errors.Is(err, board.ErrItemAbsent) {
			return ReasonlessResult{
				Outcome: NotifySkippedNoCard,
				Detail:  "the card is absent from the board",
			}, nil
		}
		return ReasonlessResult{}, err
	}
	if item.Draft {
		a.logInfo("lessonturn: reasonless comment skipped for a draft card",
			"rejection_id", id, "workspace", req.Workspace, "item", ref.Item)
		return ReasonlessResult{
			Outcome: NotifySkippedDraft,
			Detail:  "a draft issue cannot be commented on",
		}, nil
	}
	marker := ReasonlessMarker(id)
	if err := adapter.Comment(ctx, ref, ReasonlessBody(id), marker); err != nil {
		return ReasonlessResult{}, err
	}
	return ReasonlessResult{
		Outcome: NotifyPosted,
		Detail:  "reasonless comment confirmed with marker " + marker,
	}, nil
}
