package cardworkflow

import (
	"context"
	"strings"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/reviewer"
)

// CodeownerReader reads a repository's CODEOWNERS text, trying the standard
// locations. Empty text means the repository has no CODEOWNERS file.
type CodeownerReader interface {
	ReadCodeowners(ctx context.Context, workspace, repository string) (string, error)
}

// ReviewerRequest asks for the advisory reviewer of one parked card.
type ReviewerRequest struct {
	Card      CardRef
	Source    string
	Approvers []string
	Members   factory.MemberDirectory
	Paths     []string
}

// ReviewerAssignment is the bounded result stored on the gate park.
type ReviewerAssignment struct {
	Login  string
	Source string
	Reason string
}

// ResolveReviewer chooses an advisory reviewer from members.yaml or the
// repository's CODEOWNERS. Failure to read CODEOWNERS is a missed assignment,
// not a failed park: assignment never blocks a human gate.
func (a *Activities) ResolveReviewer(ctx context.Context, req ReviewerRequest) (ReviewerAssignment, error) {
	codeowners := ""
	if strings.TrimSpace(req.Source) == factory.ReviewerSourceCodeowners {
		if a.Boards == nil || a.Codeowners == nil {
			return ReviewerAssignment{Source: req.Source, Reason: "CODEOWNERS reader is not configured"}, nil
		}
		adapter, err := a.Boards(ctx, req.Card.Workspace)
		if err != nil {
			return ReviewerAssignment{Source: req.Source, Reason: "card repository is unavailable"}, nil
		}
		cardReader, ok := adapter.(board.CardReader)
		if !ok {
			return ReviewerAssignment{Source: req.Source, Reason: "card repository is unavailable"}, nil
		}
		card, err := cardReader.ReadCard(ctx, itemRef(req.Card))
		if err != nil || strings.TrimSpace(card.Repository) == "" {
			return ReviewerAssignment{Source: req.Source, Reason: "card repository is unavailable"}, nil
		}
		text, err := a.Codeowners.ReadCodeowners(ctx, req.Card.Workspace, card.Repository)
		if err != nil {
			return ReviewerAssignment{Source: req.Source, Reason: "CODEOWNERS read failed"}, nil
		}
		codeowners = text
	}
	result := reviewer.Resolve(req.Source, req.Approvers, req.Members, codeowners, req.Paths)
	return ReviewerAssignment{Login: result.Login, Source: result.Source, Reason: result.Reason}, nil
}
