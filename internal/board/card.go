package board

import "context"

// Card is the read-only content a coding run implements. Body is untrusted:
// it is written by whoever can create a card.
type Card struct {
	Title string
	Body  string
	URL   string
	// Repository is the owner/name of the repository the issue or pull
	// request belongs to. It is empty on a draft issue.
	Repository string
}

// CardReader reads one card's content. It is a separate seam from Board so a
// caller that only needs the title and body does not get move and comment.
type CardReader interface {
	ReadCard(ctx context.Context, ref ItemRef) (Card, error)
}

// ColumnReader resolves the columns a policy names to the provider's stable
// option ids. A delivery names a column, and a later move needs its id, so the
// card workflow pins the ids from the board once and keeps them.
type ColumnReader interface {
	ResolveColumns(ctx context.Context, ref ItemRef, names []string) (map[string]string, error)
}
