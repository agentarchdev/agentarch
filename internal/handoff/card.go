package handoff

import (
	"context"
	"errors"
	"fmt"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/board/githubapp"
	"github.com/agentarchdev/agentarch/internal/boardconfig"
)

// CardRequest is the workflow's read of one card as run input. It is the same
// card the run will land on when it finishes.
type CardRequest struct {
	WorkspaceID string
	Provider    string
	Board       string
	Item        string
}

// ReadCard reads a card's title, body and URL with the workspace's board
// credential. A card the credential cannot see is a permanent failure: the
// scope has to change, and a retry cannot fix it.
func (s *Service) ReadCard(ctx context.Context, req CardRequest) (board.Card, error) {
	if req.Provider != ProviderGitHub {
		return board.Card{}, permanentf("provider %q is not supported", req.Provider)
	}
	if s.Secrets == nil || s.Tokens == nil {
		return board.Card{}, permanentf("the board credential source is not configured")
	}
	creds, err := s.Secrets.Credentials(ctx, req.WorkspaceID)
	if err != nil {
		return board.Card{}, err
	}
	token, err := s.Tokens.Token(ctx, githubapp.Credentials{
		AppID:          creds.AppID,
		InstallationID: creds.InstallationID,
		PrivateKey:     creds.PrivateKey,
		Token:          creds.Token,
	})
	if err != nil {
		return board.Card{}, fmt.Errorf("credential for workspace %q: %w", req.WorkspaceID, err)
	}
	reader := s.NewCardReader(token)
	if reader == nil {
		return board.Card{}, permanentf("the board card reader is not configured")
	}
	card, err := reader.ReadCard(ctx, board.ItemRef{Board: req.Board, Item: req.Item})
	if err != nil {
		if errors.Is(err, board.ErrItemAbsent) || errors.Is(err, board.ErrAccessDenied) {
			return board.Card{}, permanentf(
				"the board credential in Secret %s cannot read its content: %v",
				s.cardSecretName(req.WorkspaceID), err,
			)
		}
		return board.Card{}, classify(fmt.Errorf("read card %s: %w", req.Item, err))
	}
	if card.Title == "" && card.Body == "" {
		return board.Card{}, permanentf("card %s has no body or title to implement", req.Item)
	}
	return card, nil
}

// cardSecretName is the Secret name an error names, so the operator can fix
// the scope rather than guess.
func (s *Service) cardSecretName(workspace string) string {
	return boardconfig.Prefix + workspace
}
