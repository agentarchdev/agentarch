// Package board defines the seam between the control plane and an external
// tracker.
//
// A Board moves an item to a named column and comments on it. No tracker
// offers a conditional write or an idempotency key, so every mutation is
// treated as unconfirmed until a read-back shows the intended state. An
// adapter returns ErrUnconfirmed rather than guessing.
package board

import (
	"context"
	"errors"
	"time"
)

// ItemRef names an item on a board.
type ItemRef struct {
	// Board is the provider's board identifier. For GitHub Projects it is the
	// project number; the adapter checks that the item belongs to it.
	Board string
	// Item is the provider's item identifier.
	Item string
}

// Item is what a read-back needs: the current column and whether the item
// carries at least one comment.
//
// Comment does its own marker-specific read, so HasComment only tells a
// caller that the item has been commented on at all.
type Item struct {
	Ref        ItemRef
	Column     string
	HasComment bool
	// Draft reports a project draft issue: a card with a title and a body that
	// exists only on the project, with no issue or pull request behind it.
	// A draft issue can be moved but never commented on, so a handoff refuses
	// one before it mutates the board.
	Draft bool
	// ContentID is the node id of the issue or pull request behind the card,
	// when the board reports one. It is the durable issue-node mapping.
	ContentID string
}

// WorkItem is one backlog card returned by a project item listing. Priority
// is the board's raw priority value (a Priority field value or a
// priority:<value> label); the puller interprets it.
type WorkItem struct {
	Ref        ItemRef
	Column     string
	Priority   string
	Title      string
	URL        string
	Repository string
	ContentID  string
	Draft      bool
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// ItemLister lists project items in the named columns. An anchor repository
// names the owner whose project the listing reads; installation tokens cannot
// use viewer.projectV2 for an organization project. It is an optional extension
// of Board used by the backlog puller.
type ItemLister interface {
	ListItems(ctx context.Context, repository, boardID string, columns []string) ([]WorkItem, error)
}

// Board is the narrow seam to one tracker. The run workflow is its only
// caller in this slice.
type Board interface {
	// Read returns the item's current column and comment state.
	Read(ctx context.Context, ref ItemRef) (Item, error)
	// Move puts the item in the named column and confirms it by reading the
	// item back. A column the board does not define is ErrColumnAbsent.
	Move(ctx context.Context, ref ItemRef, column string) error
	// Comment posts body unless the item already carries a comment containing
	// marker, then confirms the marker by reading the comments back.
	Comment(ctx context.Context, ref ItemRef, body, marker string) error
}

var (
	// ErrUnconfirmed reports a mutation whose effect could not be established.
	// The board may or may not have applied it.
	ErrUnconfirmed = errors.New("board: mutation could not be confirmed")
	// ErrColumnAbsent reports a column the board does not define, or one whose
	// name is ambiguous.
	ErrColumnAbsent = errors.New("board: column not found on the board")
	// ErrItemAbsent reports an item the board does not hold, or one that
	// belongs to a different board than the reference names.
	ErrItemAbsent = errors.New("board: item not found")
	// ErrAccessDenied reports a credential the tracker refused. It is not
	// transient: the token's scope has to change, so a retry would spend the
	// handoff's attempts without changing the answer.
	ErrAccessDenied = errors.New("board: access denied")
)

// RateLimitError reports a tracker rate limit or secondary limit. It is
// transient and carries the provider's requested wait time, when one was sent.
type RateLimitError struct {
	RetryAfter time.Duration
	Message    string
}

func (e *RateLimitError) Error() string {
	if e == nil {
		return "board: rate limited"
	}
	if e.Message == "" {
		return "board: rate limited"
	}
	return "board: rate limited: " + e.Message
}
