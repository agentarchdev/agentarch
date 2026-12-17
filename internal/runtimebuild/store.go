package runtimebuild

import (
	"context"
	"encoding/base64"
	"strings"
	"time"
)

// Store is the durable runtime build record store. Postgres is the production
// implementation; MemoryStore backs unit tests and local development.
type Store interface {
	// CreateBuild persists a queued build. It returns an existing record for
	// an idempotency-key replay (same request hash), for a duplicate content
	// key, and ErrIdempotencyConflict for a key reused with a different body.
	CreateBuild(ctx context.Context, prepared PreparedBuild, idempotencyKey string, now time.Time) (Build, bool, error)
	GetBuild(ctx context.Context, id string) (Build, error)
	ListBuilds(ctx context.Context, filter ListFilter) (BuildList, error)

	// ClaimQueued leases the oldest queued build when fewer than concurrency
	// builds are dispatching/building/pinning. It returns ok=false when there
	// is no claimable work.
	ClaimQueued(ctx context.Context, owner string, now time.Time, lease time.Duration, concurrency int) (Build, bool, error)
	// ClaimPoll leases the oldest dispatching/building build whose poll_after
	// has passed.
	ClaimPoll(ctx context.Context, owner string, now time.Time, lease time.Duration) (Build, bool, error)
	// ClaimPinning leases a pinning build whose lease expired (crash recovery).
	ClaimPinning(ctx context.Context, owner string, now time.Time, lease time.Duration) (Build, bool, error)
	// UpdateLeased applies fn to a leased, non-terminal build and persists the
	// result. Returning ErrLeaseLost when the lease is gone or the build became
	// terminal concurrently. The caller's lease is renewed to now+lease.
	UpdateLeased(ctx context.Context, id, owner string, now time.Time, lease time.Duration, fn func(*Build) error) (Build, error)

	// CancelBuild marks a non-terminal build canceled and returns the record.
	// It returns ErrNotCancelable for terminal builds. The prior workflow run
	// id stays on the record so the caller can ask GitHub to cancel it.
	CancelBuild(ctx context.Context, id string, now time.Time) (Build, error)
	// TakeCancelPending leases canceled builds whose workflow run still needs
	// a cancel call.
	TakeCancelPending(ctx context.Context, owner string, now time.Time, lease time.Duration) (Build, bool, error)
	// FinishCancel clears the pending cancel flag (success or failure; the
	// build is already canceled locally) for a leased cancel attempt.
	FinishCancel(ctx context.Context, id, owner string, now time.Time) error
	// ClearCancelPending clears the flag after a direct API cancel attempt.
	ClearCancelPending(ctx context.Context, id string, now time.Time) error

	// RetryPin transitions a failed build whose failure stage is pin and whose
	// image digest is verified to pinning under a lease. A build whose pin is
	// already open/succeeded returns ok=false and no error (idempotent).
	RetryPin(ctx context.Context, id, owner string, now time.Time, lease time.Duration) (Build, bool, error)

	// MarkPinsSuperseded marks prior records in repository whose pin PR numbers
	// were closed by a newer pin proposal as pin_state=superseded.
	MarkPinsSuperseded(ctx context.Context, repository string, prNumbers []int, now time.Time) error

	// Base state and sweep coordination.
	GetBaseState(ctx context.Context) (BaseState, error)
	ClaimBaseSweep(ctx context.Context, owner string, now time.Time, lease time.Duration) (bool, error)
	CompleteBaseSweep(ctx context.Context, owner string, now time.Time, state BaseState) error
	ReleaseBaseSweep(ctx context.Context, owner string) error
}

// encodeCursor builds an opaque pagination cursor.
func encodeCursor(createdAt time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(createdAt.UTC().Format(time.RFC3339Nano) + "|" + id))
}

// decodeCursor parses an opaque pagination cursor.
func decodeCursor(cursor string) (time.Time, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, "", ErrInvalidCursor
	}
	at, id, found := strings.Cut(string(raw), "|")
	if !found || id == "" {
		return time.Time{}, "", ErrInvalidCursor
	}
	parsed, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return time.Time{}, "", ErrInvalidCursor
	}
	return parsed.UTC(), id, nil
}

// NormalizeListFilter applies list defaults and validates status/runtime
// filters.
func NormalizeListFilter(filter ListFilter) (ListFilter, *FailureError) {
	if filter.Status != "" {
		switch filter.Status {
		case StatusQueued, StatusDispatching, StatusBuilding, StatusPinning,
			StatusSucceeded, StatusFailed, StatusCanceled:
		default:
			return filter, NewValidationError("bad_request", "unknown status %q", filter.Status)
		}
	}
	if filter.Runtime != "" && !runtimeNamePattern.MatchString(filter.Runtime) {
		return filter, NewValidationError("bad_request", "invalid runtime filter %q", filter.Runtime)
	}
	if filter.Limit <= 0 {
		filter.Limit = DefaultBuildsPageSize
	}
	if filter.Limit > MaxBuildsPageSize {
		filter.Limit = MaxBuildsPageSize
	}
	if filter.Cursor != "" {
		if _, _, err := decodeCursor(filter.Cursor); err != nil {
			return filter, NewValidationError("bad_request", "invalid pagination cursor")
		}
	}
	return filter, nil
}

// NewBuildFromPrepared constructs a queued build record from validated input.
func NewBuildFromPrepared(prepared PreparedBuild, idempotencyKey string, now time.Time) Build {
	now = now.UTC()
	build := Build{
		ID:     jobID(),
		Status: StatusQueued,
		Stage:  StageQueued,
		Recipe: RecipeRef{
			Repository: prepared.Repository,
			Commit:     prepared.RecipeCommit,
			Path:       prepared.RecipePath,
			Name:       prepared.Runtime,
			Digest:     prepared.RecipeDigest,
		},
		Base:               BaseRef{Image: prepared.BaseImage, Digest: prepared.BaseDigest},
		Platforms:          PlatformsRef{Requested: append([]string(nil), prepared.Platforms...)},
		Trigger:            prepared.Trigger,
		PreviousBaseDigest: prepared.PreviousBaseDigest,
		RequestedBy:        prepared.RequestedBy,
		StageHistory:       []StageEvent{{Stage: StageQueued, At: now}},
		CreatedAt:          now,
		UpdatedAt:          now,
		IdempotencyKey:     idempotencyKey,
		RequestHash:        prepared.RequestHash,
		ContentKey:         prepared.ContentKey(),
		RecipeYAML:         prepared.RecipeYAML,
		ImageRepository:    prepared.ImageRepository,
		Pin:                PinRef{State: PinNone},
	}
	build.SyncDerived()
	return build
}

// jobID is the build id generator, overridable in tests for determinism.
var jobID = NewBuildID
