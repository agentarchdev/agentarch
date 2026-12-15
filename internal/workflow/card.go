package workflow

import "context"

// CardRequest names the board item a coding run implements. The workspace's
// board credential reads it; the card text becomes untrusted run input.
type CardRequest struct {
	WorkspaceID string `json:"workspace_id"`
	Provider    string `json:"provider"`
	Board       string `json:"board"`
	Item        string `json:"item"`
}

// Card is the read-only content a coding run needs. Body is untrusted: it is
// written by whoever can create a card.
type Card struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	URL   string `json:"url"`
}

// CardReader reads one card with the workspace's board credential. Nil leaves
// coding runs unable to start.
type CardReader interface {
	Read(ctx context.Context, req CardRequest) (Card, error)
}

// GitTokens mints the repository credential for one coding run. The token is
// scoped to the one repository, lasts an hour, and never enters workflow
// history or the run record.
type GitTokens interface {
	// Token mints the write-capable coding credential for one repository.
	Token(ctx context.Context, workspace, repository string) (string, error)
	// ReadOnlyToken mints the read-only verify credential for one repository.
	ReadOnlyToken(ctx context.Context, workspace, repository string) (string, error)
}
