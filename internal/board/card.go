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

// CardDraft asks the tracker to ensure one project card backed by an issue.
// When ExistingIssue is set the adapter adopts that issue instead of creating
// one; otherwise Marker makes issue creation idempotent across retries.
type CardDraft struct {
	Board      string
	Repository string
	Column     string
	Title      string
	Body       string
	Marker     string
	// ExistingIssue adopts an issue that already exists (for example from an
	// issues webhook) instead of creating a new one.
	ExistingIssue *IssueRef
	// ExistingTitle and ExistingBody are optional metadata for an adopted
	// issue; the adapter reads the issue back when it needs them.
	ExistingTitle string
	ExistingBody  string
}

// CreatedCard is the confirmed card and issue an intake path landed on.
type CreatedCard struct {
	Ref     ItemRef
	Issue   IssueRef
	Column  string
	Created bool
}

// CardCreator ensures an issue exists and is an item in the configured board
// and column, confirming each write by reading the tracker back.
type CardCreator interface {
	EnsureIssueCard(ctx context.Context, draft CardDraft) (CreatedCard, error)
}
