package board

import (
	"context"
	"errors"
)

// IssueRef names an issue on the tracker, as opposed to an item on a project.
// A project item is what a board holds and moves; an issue is what a person
// and a coding run read. A child card is both: one issue, added to the parent's
// project.
type IssueRef struct {
	// ID is the provider's node id for the issue.
	ID string
	// Number is the provider's per-repository issue number.
	Number int
	// URL is the issue's address, so a turn record can name it.
	URL string
}

// IssueDraft is the content of a child issue.
//
// Marker is a line the body carries and nothing else does. Creation has no
// idempotency key on any tracker this seam supports, so a lost response is
// answered by searching for the marker, not by guessing: a retry that finds it
// reuses that issue, and a retry that does not create one twice finds nothing
// twice.
type IssueDraft struct {
	Title string
	Body  string
	// Marker must be non-empty. A draft without one is refused: an issue
	// nobody can find again is exactly the duplicate this seam prevents.
	Marker string
}

// Child is what a marker search found.
type Child struct {
	// Issue is the issue whose body carries the marker.
	Issue IssueRef
	// Item is the project item for that issue, valid only when OnProject.
	Item ItemRef
	// OnProject reports whether the issue is already an item of the parent's
	// project. A child created before a lost AddItemToProject response is on
	// the tracker but not yet on the board, and adding it again would be the
	// duplicate the marker exists to prevent.
	OnProject bool
}

// IssueWriter is the part of a board that can create a child card for a plan
// task. It is a separate seam from Board so a caller that only mirrors plans
// does not get issue creation, and so a board without child support still
// serves the rest.
//
// Every method confirms by reading the tracker back. A response whose effect
// could not be established is ErrUnconfirmed, never a nil that invents an
// outcome.
type IssueWriter interface {
	// CreateIssue creates an issue in the same repository as parent, carrying
	// draft.Marker in its body, and confirms it by reading the issue back.
	CreateIssue(ctx context.Context, parent ItemRef, draft IssueDraft) (IssueRef, error)
	// AddItemToProject adds issue to the parent's project and returns the new
	// item, confirmed by reading it back.
	AddItemToProject(ctx context.Context, parent ItemRef, issue IssueRef) (ItemRef, error)
	// LinkParent makes child a sub-issue of the parent's issue. A child that
	// is already linked is a no-op, so a retried materialization does not ask
	// the tracker twice.
	LinkParent(ctx context.Context, parent ItemRef, child IssueRef) error
	// FindChild returns the issue whose body carries marker, and its project
	// item when it already has one. ok is false when nothing carries the
	// marker: the absence of a child is an answer, not an error.
	FindChild(ctx context.Context, parent ItemRef, marker string) (Child, bool, error)
}

// ErrMarkerRequired reports a child issue drafted without the marker that makes
// it findable after a lost response.
var ErrMarkerRequired = errors.New("board: a child issue needs its marker")
