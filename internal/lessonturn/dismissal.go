package lessonturn

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/agentarchdev/agentarch/internal/rejection"
)

// DismissalChecker re-reads the explicit review-dismissal signal for a
// rejection. Both ResolveRejection and the publish/retire path use the same
// action-scoped lookup so a later submitted signal never stands in for a
// dismissal, and a dismissal always wins.
type DismissalChecker struct {
	Rejections RejectionStore
}

// Dismissed reports whether an explicit dismissal action is recorded for the
// rejection. A missing signal is not a dismissal; a store error is returned so
// the caller can fail closed.
func (c DismissalChecker) Dismissed(ctx context.Context, rejectionID string) (bool, error) {
	id := strings.TrimSpace(rejectionID)
	if id == "" {
		return false, errors.New("lessonturn: rejection id is required")
	}
	if c.Rejections == nil {
		return false, errors.New("lessonturn: rejection store is not configured")
	}
	base, err := c.Rejections.GetSignal(ctx, id)
	if err != nil {
		if errors.Is(err, rejection.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("lessonturn: read rejection signal %q: %w", id, err)
	}
	if err := base.Validate(); err != nil {
		return false, fmt.Errorf("lessonturn: rejection signal %q is invalid: %w", id, err)
	}
	if base.RejectionID != id {
		return false, fmt.Errorf("lessonturn: signal %q holds rejection %q", id, base.RejectionID)
	}
	if base.Source != rejection.SourcePullRequestReview {
		return false, nil
	}
	dismissed, err := c.Rejections.GetSignalForAction(ctx, base.EventKey(), rejection.SignalActionDismissed)
	if err != nil {
		if errors.Is(err, rejection.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("lessonturn: read dismissal signal for %q: %w", id, err)
	}
	if err := dismissed.Validate(); err != nil {
		return false, fmt.Errorf("lessonturn: dismissal signal for %q is invalid: %w", id, err)
	}
	if dismissed.RejectionID != id {
		return false, fmt.Errorf("lessonturn: dismissal signal for %q holds rejection %q", id, dismissed.RejectionID)
	}
	if dismissed.Source != rejection.SourcePullRequestReview ||
		dismissed.Action() != rejection.SignalActionDismissed {
		return false, fmt.Errorf("lessonturn: signal %q is not a review dismissal", id)
	}
	return true, nil
}
