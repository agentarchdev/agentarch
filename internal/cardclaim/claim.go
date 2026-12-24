// Package cardclaim owns the durable exclusive claim on a card.
package cardclaim

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardref"
)

// Errors returned by the claim store.
var (
	ErrHeld        = errors.New("cardclaim: card is held by another holder")
	ErrStale       = errors.New("cardclaim: claim token is stale")
	ErrNotFound    = errors.New("cardclaim: claim not found")
	ErrConcurrency = errors.New("cardclaim: card run concurrency limit reached")
	ErrConflict    = errors.New("cardclaim: conflicting link")
	ErrInvalid     = errors.New("cardclaim: invalid request")
)

// Claim states stored in card_claims.state.
const (
	StateActive   = "active"
	StateReleased = "released"
	StateExpired  = "expired"
)

// Holder identifies the owner of a claim.
type Holder struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// String names a holder in errors and API problems.
func (h Holder) String() string {
	if h.Kind == "" {
		return h.ID
	}
	if h.ID == "" {
		return h.Kind
	}
	return h.Kind + ":" + h.ID
}

// IsZero reports whether no holder is set.
func (h Holder) IsZero() bool { return h.Kind == "" && h.ID == "" }

// Requester records who asked for the claimed work.
type Requester struct {
	Kind       string `json:"kind,omitempty"`
	ID         string `json:"id,omitempty"`
	Login      string `json:"login,omitempty"`
	ActorType  string `json:"actor_type,omitempty"`
	Resolution string `json:"resolution,omitempty"`
}

// Claim is one durable card claim.
type Claim struct {
	CardKey      string     `json:"card_key"`
	ClaimID      string     `json:"claim_id"`
	Provider     string     `json:"card_provider"`
	Project      string     `json:"card_project"`
	Item         string     `json:"card_item"`
	CardURL      string     `json:"card_url,omitempty"`
	Holder       Holder     `json:"holder"`
	Requester    Requester  `json:"requester,omitempty"`
	FencingToken int64      `json:"fencing_token"`
	State        string     `json:"state"`
	AcquiredAt   time.Time  `json:"acquired_at"`
	RenewedAt    time.Time  `json:"renewed_at"`
	ExpiresAt    time.Time  `json:"expires_at"`
	ReleasedAt   *time.Time `json:"released_at,omitempty"`
}

// Active reports whether the claim is usable at now.
func (c Claim) Active(now time.Time) bool {
	return c.State == StateActive && now.Before(c.ExpiresAt)
}

// HeldError names the live holder when acquisition loses the claim.
type HeldError struct {
	Claim Claim
}

func (e HeldError) Error() string {
	return fmt.Sprintf("card %s is already claimed by %s", e.Claim.CardKey, e.Claim.Holder.String())
}

// Unwrap makes errors.Is(err, ErrHeld) true.
func (e HeldError) Unwrap() error { return ErrHeld }

// AcquireRequest asks for the card claim, creating it or taking over an
// expired, released, or expired-state claim.
type AcquireRequest struct {
	Card      cardref.Ref
	Provider  string
	CardURL   string
	ClaimID   string
	Holder    Holder
	Requester Requester
	Lease     time.Duration
	Now       time.Time
	// Optional issue-node mapping written with the first claim.
	IssueNodeID string
	IssueRepo   string
	IssueURL    string
}

// RenewRequest extends an active claim lease.
type RenewRequest struct {
	CardKey      string
	ClaimID      string
	Holder       Holder
	FencingToken int64
	Lease        time.Duration
	Now          time.Time
}

// ReleaseRequest releases an active claim.
type ReleaseRequest struct {
	CardKey      string
	ClaimID      string
	Holder       Holder
	FencingToken int64
	Now          time.Time
}

// VerifyRequest checks that a holder still owns an unexpired claim.
type VerifyRequest struct {
	CardKey      string
	ClaimID      string
	Holder       *Holder
	FencingToken int64
	Now          time.Time
}

// RunLink links a run to the card claim.
type RunLink struct {
	RunID        string
	CardKey      string
	ClaimID      string
	FencingToken int64
	Stage        string
	Role         string
	Kind         string
	Now          time.Time
}

// PullRequestLink links a pull request opened by a run.
type PullRequestLink struct {
	CardKey      string
	ClaimID      string
	FencingToken int64
	RunID        string
	Repo         string
	Number       int64
	URL          string
	HeadCommit   string
	// Branch is the server-generated run branch the pull request was opened
	// from. OriginalRunID is the run that opened it; a follow-up updates RunID
	// and HeadCommit but keeps the original run and branch identity.
	Branch        string
	OriginalRunID string
	Now           time.Time
	// FollowUp marks a link written by a same-card follow-up run. It may move
	// the linked run and head commit forward, while cross-card, stale-token and
	// same-run head conflicts are still refused.
	FollowUp bool
}

// PullRequestRecord is the durable link between a linked pull request and the
// card claim that owns it. It is read by the PR feedback path as positive
// proof that the pull request, branch and original run belong to this card.
type PullRequestRecord struct {
	CardKey       string
	RunID         string
	Repo          string
	Number        int64
	URL           string
	HeadCommit    string
	Branch        string
	OriginalRunID string
}

// PullRequestLookup reads pull-request links. It is an optional extension of
// Store so existing stores and test doubles need not implement it.
type PullRequestLookup interface {
	LookupPullRequest(ctx context.Context, repo string, number int64) (PullRequestRecord, bool, error)
}

// CardPullRequestLookup lists a card's linked pull requests, newest first. It
// is an optional extension of Store used when a rework reuses the card's
// current pull request; stores that omit it fall back to run metadata.
type CardPullRequestLookup interface {
	LookupCardPullRequests(ctx context.Context, cardKey string) ([]PullRequestRecord, error)
}

// IssueLink maps an issue node to a card.
type IssueLink struct {
	IssueNodeID  string    `json:"issue_node_id"`
	CardKey      string    `json:"card_key"`
	Provider     string    `json:"provider"`
	Project      string    `json:"project"`
	Item         string    `json:"item"`
	Repository   string    `json:"repository,omitempty"`
	IssueURL     string    `json:"issue_url,omitempty"`
	FencingToken int64     `json:"-"`
	Now          time.Time `json:"-"`
}

// Store is the durable card claim API.
type Store interface {
	Acquire(ctx context.Context, req AcquireRequest) (Claim, error)
	Renew(ctx context.Context, req RenewRequest) (Claim, error)
	Release(ctx context.Context, req ReleaseRequest) (Claim, error)
	Verify(ctx context.Context, req VerifyRequest) (Claim, error)
	LinkRun(ctx context.Context, req RunLink, limit int) (Claim, error)
	EndRun(ctx context.Context, runID string) error
	LinkPullRequest(ctx context.Context, req PullRequestLink) error
	LiveRuns(ctx context.Context, cardKey string) (int, error)
	LinkIssue(ctx context.Context, req IssueLink) error
	LookupIssue(ctx context.Context, issueNodeID string) (IssueLink, bool, error)
}
