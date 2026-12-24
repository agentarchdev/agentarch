package cardclaim

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/postgres"
)

const defaultLease = 5 * time.Minute

// SQLStore is the Postgres implementation of Store.
type SQLStore struct {
	db     postgres.DB
	ledger *ledger.Store
}

// New returns a claim store. decisions may be nil when no ledger is wired.
func New(db postgres.DB, decisions *ledger.Store) *SQLStore {
	return &SQLStore{db: db, ledger: decisions}
}

var _ Store = (*SQLStore)(nil)

const claimColumns = `SELECT
	card_key, claim_id, card_provider, card_project, card_item, COALESCE(card_url, ''),
	holder_kind, holder_id,
	COALESCE(requester_kind, ''), COALESCE(requester_id, ''), COALESCE(requester_login, ''),
	COALESCE(requester_actor_type, ''), COALESCE(requester_resolution, ''),
	fencing_token, state, acquired_at, renewed_at, expires_at, released_at
	FROM card_claims`

// Acquire creates a claim, returns an existing live claim held by the same
// holder, or takes over a released/expired claim with a higher fencing token.
func (s *SQLStore) Acquire(ctx context.Context, req AcquireRequest) (Claim, error) {
	if req.Card.IsZero() || req.Holder.IsZero() {
		return Claim{}, fmt.Errorf("%w: card, holder, and lease are required", ErrInvalid)
	}
	if req.ClaimID == "" {
		req.ClaimID = req.Card.Key()
	}
	if req.Provider == "" {
		req.Provider = "github"
	}
	lease := req.Lease
	if lease <= 0 {
		lease = defaultLease
	}
	now := req.Now.UTC()
	if now.IsZero() || req.Now.IsZero() {
		now = time.Now().UTC()
	}
	cardKey := req.Card.Key()
	expires := now.Add(lease)

	var out Claim
	err := postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		existing, found, err := lockClaim(ctx, tx, cardKey)
		if err != nil {
			return err
		}
		if found {
			if existing.Active(now) && existing.Holder == req.Holder {
				if _, err := tx.Exec(ctx, `
					UPDATE card_claims
					SET renewed_at = $2, expires_at = $3,
					    card_url = COALESCE(NULLIF($4, ''), card_url)
					WHERE card_key = $1`,
					cardKey, now, expires, req.CardURL,
				); err != nil {
					return fmt.Errorf("refresh held claim: %w", err)
				}
				existing.RenewedAt = now
				existing.ExpiresAt = expires
				if req.CardURL != "" {
					existing.CardURL = req.CardURL
				}
				if existing.Requester.IsZero() && !req.Requester.IsZero() {
					existing.Requester = req.Requester
				}
				if req.IssueNodeID != "" {
					if err := linkIssueTx(ctx, tx, IssueLink{
						IssueNodeID: req.IssueNodeID,
						CardKey:     cardKey,
						Provider:    req.Provider,
						Project:     req.Card.Project,
						Item:        req.Card.Item,
						Repository:  req.IssueRepo,
						IssueURL:    req.IssueURL,
						Now:         now,
					}); err != nil {
						return err
					}
				}
				out = existing
				return nil
			}
			if existing.Active(now) {
				return HeldError{Claim: existing}
			}
			token := existing.FencingToken + 1
			if _, err := tx.Exec(ctx, `
				UPDATE card_claims SET
					claim_id = $2,
					card_provider = $3, card_project = $4, card_item = $5, card_url = $6,
					holder_kind = $7, holder_id = $8,
					requester_kind = $9, requester_id = $10, requester_login = $11,
					requester_actor_type = $12, requester_resolution = $13,
					fencing_token = $14, state = 'active',
					acquired_at = $15, renewed_at = $15, expires_at = $16,
					released_at = NULL
				WHERE card_key = $1`,
				cardKey, req.ClaimID, req.Provider, req.Card.Project, req.Card.Item, nullString(req.CardURL),
				req.Holder.Kind, req.Holder.ID,
				nullString(req.Requester.Kind), nullString(req.Requester.ID), nullString(req.Requester.Login),
				nullString(req.Requester.ActorType), nullString(req.Requester.Resolution),
				token, now, expires,
			); err != nil {
				return fmt.Errorf("take over claim: %w", err)
			}
			out = Claim{
				CardKey: cardKey, ClaimID: req.ClaimID, Provider: req.Provider,
				Project: req.Card.Project, Item: req.Card.Item, CardURL: req.CardURL,
				Holder: req.Holder, Requester: req.Requester,
				FencingToken: token, State: StateActive,
				AcquiredAt: now, RenewedAt: now, ExpiresAt: expires,
			}
		} else {
			if _, err := tx.Exec(ctx, `
				INSERT INTO card_claims (
					card_key, claim_id, card_provider, card_project, card_item, card_url,
					holder_kind, holder_id,
					requester_kind, requester_id, requester_login, requester_actor_type, requester_resolution,
					fencing_token, state, acquired_at, renewed_at, expires_at
				) VALUES (
					$1, $2, $3, $4, $5, $6,
					$7, $8,
					$9, $10, $11, $12, $13,
					1, 'active', $14, $14, $15
				)`,
				cardKey, req.ClaimID, req.Provider, req.Card.Project, req.Card.Item, nullString(req.CardURL),
				req.Holder.Kind, req.Holder.ID,
				nullString(req.Requester.Kind), nullString(req.Requester.ID), nullString(req.Requester.Login),
				nullString(req.Requester.ActorType), nullString(req.Requester.Resolution),
				now, expires,
			); err != nil {
				return fmt.Errorf("insert claim: %w", err)
			}
			out = Claim{
				CardKey: cardKey, ClaimID: req.ClaimID, Provider: req.Provider,
				Project: req.Card.Project, Item: req.Card.Item, CardURL: req.CardURL,
				Holder: req.Holder, Requester: req.Requester,
				FencingToken: 1, State: StateActive,
				AcquiredAt: now, RenewedAt: now, ExpiresAt: expires,
			}
		}
		if req.IssueNodeID != "" {
			if err := linkIssueTx(ctx, tx, IssueLink{
				IssueNodeID: req.IssueNodeID,
				CardKey:     cardKey,
				Provider:    req.Provider,
				Project:     req.Card.Project,
				Item:        req.Card.Item,
				Repository:  req.IssueRepo,
				IssueURL:    req.IssueURL,
				Now:         now,
			}); err != nil {
				return err
			}
		}
		if err := s.appendClaimDecision(ctx, tx, "claim_acquired", out, now); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return Claim{}, err
	}
	return out, nil
}

// FindClaim returns a card's claim whether active or not. It is a read, so a
// failed lookup stays retryable and never mutates the claim.
func (s *SQLStore) FindClaim(ctx context.Context, cardKey string) (Claim, bool, error) {
	return getClaim(ctx, s.db, cardKey)
}

// Renew extends an active claim when holder, claim, and token match.
func (s *SQLStore) Renew(ctx context.Context, req RenewRequest) (Claim, error) {
	if req.CardKey == "" || req.Holder.IsZero() || req.FencingToken == 0 {
		return Claim{}, fmt.Errorf("%w: card, holder, and token are required", ErrInvalid)
	}
	lease := req.Lease
	if lease <= 0 {
		lease = defaultLease
	}
	now := req.Now.UTC()
	if req.Now.IsZero() {
		now = time.Now().UTC()
	}
	expires := now.Add(lease)
	var out Claim
	err := postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		claim, found, err := lockClaim(ctx, tx, req.CardKey)
		if err != nil {
			return err
		}
		if !found || !claim.Active(now) || claim.Holder != req.Holder ||
			claim.FencingToken != req.FencingToken ||
			(req.ClaimID != "" && claim.ClaimID != req.ClaimID) {
			return fmt.Errorf("%w: renew %s", ErrStale, req.CardKey)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE card_claims SET renewed_at = $2, expires_at = $3 WHERE card_key = $1`,
			req.CardKey, now, expires,
		); err != nil {
			return fmt.Errorf("renew claim: %w", err)
		}
		claim.RenewedAt = now
		claim.ExpiresAt = expires
		out = claim
		return nil
	})
	if err != nil {
		return Claim{}, err
	}
	return out, nil
}

// Release marks an active claim released. Releasing the same holder/token
// again is idempotent.
func (s *SQLStore) Release(ctx context.Context, req ReleaseRequest) (Claim, error) {
	if req.CardKey == "" || req.FencingToken == 0 {
		return Claim{}, fmt.Errorf("%w: card and token are required", ErrInvalid)
	}
	now := req.Now.UTC()
	if req.Now.IsZero() {
		now = time.Now().UTC()
	}
	var out Claim
	err := postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		claim, found, err := lockClaim(ctx, tx, req.CardKey)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: release %s", ErrStale, req.CardKey)
		}
		if claim.FencingToken != req.FencingToken ||
			(!req.Holder.IsZero() && claim.Holder != req.Holder) ||
			(req.ClaimID != "" && claim.ClaimID != req.ClaimID) {
			return fmt.Errorf("%w: release %s", ErrStale, req.CardKey)
		}
		if claim.State == StateReleased {
			out = claim
			return nil
		}
		if claim.State != StateActive {
			return fmt.Errorf("%w: release %s", ErrStale, req.CardKey)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE card_claims SET state = 'released', released_at = $2
			WHERE card_key = $1`, req.CardKey, now,
		); err != nil {
			return fmt.Errorf("release claim: %w", err)
		}
		claim.State = StateReleased
		claim.ReleasedAt = &now
		if err := s.appendClaimDecision(ctx, tx, "claim_released", claim, now); err != nil {
			return err
		}
		out = claim
		return nil
	})
	if err != nil {
		return Claim{}, err
	}
	return out, nil
}

// Verify checks that token still names the live holder of the claim.
func (s *SQLStore) Verify(ctx context.Context, req VerifyRequest) (Claim, error) {
	if req.CardKey == "" || req.FencingToken == 0 {
		return Claim{}, fmt.Errorf("%w: card and token are required", ErrInvalid)
	}
	now := req.Now.UTC()
	if req.Now.IsZero() {
		now = time.Now().UTC()
	}
	claim, found, err := getClaim(ctx, s.db, req.CardKey)
	if err != nil {
		return Claim{}, err
	}
	if !found {
		return Claim{}, fmt.Errorf("%w: %s", ErrStale, req.CardKey)
	}
	if err := verifyClaim(claim, req, now); err != nil {
		return Claim{}, err
	}
	return claim, nil
}

// LinkRun links a run under a live claim, enforcing the optional live-run
// limit inside the claim transaction.
func (s *SQLStore) LinkRun(ctx context.Context, req RunLink, limit int) (Claim, error) {
	if req.RunID == "" || req.CardKey == "" || req.FencingToken == 0 {
		return Claim{}, fmt.Errorf("%w: run, card, and token are required", ErrInvalid)
	}
	now := req.Now.UTC()
	if req.Now.IsZero() {
		now = time.Now().UTC()
	}
	var out Claim
	err := postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		claim, found, err := lockClaim(ctx, tx, req.CardKey)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: link run %s", ErrStale, req.CardKey)
		}
		if err := verifyClaim(claim, VerifyRequest{
			CardKey: req.CardKey, ClaimID: req.ClaimID, FencingToken: req.FencingToken,
		}, now); err != nil {
			return err
		}

		var existingCard, existingClaim string
		var existingToken int64
		err = tx.QueryRow(ctx, `
			SELECT card_key, claim_id, fencing_token FROM claim_runs WHERE run_id = $1`,
			req.RunID,
		).Scan(&existingCard, &existingClaim, &existingToken)
		if err == nil {
			if existingCard == claim.CardKey && existingClaim == claim.ClaimID && existingToken == claim.FencingToken {
				out = claim
				return nil
			}
			return fmt.Errorf("%w: run %s is linked to another claim", ErrConflict, req.RunID)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read claim run: %w", err)
		}

		if limit > 0 {
			var live int
			if err := tx.QueryRow(ctx, `
				SELECT count(*) FROM claim_runs WHERE card_key = $1 AND ended_at IS NULL`,
				claim.CardKey,
			).Scan(&live); err != nil {
				return fmt.Errorf("count live runs: %w", err)
			}
			if live >= limit {
				return fmt.Errorf("%w: %d live runs, limit %d", ErrConcurrency, live, limit)
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO claim_runs (
				run_id, card_key, claim_id, fencing_token, stage, role, kind, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			req.RunID, claim.CardKey, claim.ClaimID, req.FencingToken,
			nullString(req.Stage), nullString(req.Role), nullString(req.Kind), now,
		); err != nil {
			return fmt.Errorf("insert claim run: %w", err)
		}
		out = claim
		return nil
	})
	if err != nil {
		return Claim{}, err
	}
	return out, nil
}

// EndRun marks a linked run ended. It is idempotent and leaves unknown runs
// alone.
func (s *SQLStore) EndRun(ctx context.Context, runID string) error {
	if runID == "" {
		return nil
	}
	now := time.Now().UTC()
	return postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		var cardKey string
		err := tx.QueryRow(ctx, `
			SELECT card_key FROM claim_runs WHERE run_id = $1 FOR UPDATE`, runID,
		).Scan(&cardKey)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read claim run: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE claim_runs SET ended_at = COALESCE(ended_at, $2) WHERE run_id = $1`,
			runID, now,
		); err != nil {
			return fmt.Errorf("end claim run: %w", err)
		}
		claim, found, err := lockClaim(ctx, tx, cardKey)
		if err != nil {
			return err
		}
		if !found || claim.State != StateActive ||
			claim.Holder.Kind != "run" || claim.Holder.ID != runID {
			return nil
		}
		if _, err := tx.Exec(ctx, `
			UPDATE card_claims SET state = 'released', released_at = $2
			WHERE card_key = $1`, cardKey, now,
		); err != nil {
			return fmt.Errorf("release direct run claim: %w", err)
		}
		claim.State = StateReleased
		claim.ReleasedAt = &now
		if err := s.appendClaimDecision(ctx, tx, "claim_released", claim, now); err != nil {
			return err
		}
		return nil
	})
}

// LinkPullRequest links a PR after verifying the claim fence.
func (s *SQLStore) LinkPullRequest(ctx context.Context, req PullRequestLink) error {
	if req.CardKey == "" || req.FencingToken == 0 || req.RunID == "" ||
		req.Repo == "" || req.Number <= 0 || req.URL == "" {
		return fmt.Errorf("%w: card, token, run, repo, number, and url are required", ErrInvalid)
	}
	now := req.Now.UTC()
	if req.Now.IsZero() {
		now = time.Now().UTC()
	}
	return postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		claim, found, err := lockClaim(ctx, tx, req.CardKey)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: link pull request %s", ErrStale, req.CardKey)
		}
		if err := verifyClaim(claim, VerifyRequest{
			CardKey: req.CardKey, ClaimID: req.ClaimID, FencingToken: req.FencingToken,
		}, now); err != nil {
			return err
		}

		var existingCard, existingRun, existingURL, existingBranch, existingOriginal string
		var existingHead *string
		err = tx.QueryRow(ctx, `
			SELECT card_key, run_id, url, head_commit, branch, original_run_id
			FROM claim_pull_requests
			WHERE repo = $1 AND number = $2
			FOR UPDATE`,
			req.Repo, req.Number,
		).Scan(&existingCard, &existingRun, &existingURL, &existingHead, &existingBranch, &existingOriginal)
		if err == nil {
			if existingCard != claim.CardKey {
				return fmt.Errorf("%w: pull request %s#%d is linked to another claim", ErrConflict, req.Repo, req.Number)
			}
			branch := strings.TrimSpace(existingBranch)
			if branch != "" && strings.TrimSpace(req.Branch) != "" && branch != strings.TrimSpace(req.Branch) {
				return fmt.Errorf("%w: pull request %s#%d branch changed from %s to %s", ErrConflict, req.Repo, req.Number, branch, req.Branch)
			}
			if branch == "" {
				branch = strings.TrimSpace(req.Branch)
			}
			original := strings.TrimSpace(existingOriginal)
			if original != "" && strings.TrimSpace(req.OriginalRunID) != "" && original != strings.TrimSpace(req.OriginalRunID) {
				return fmt.Errorf("%w: pull request %s#%d original run changed from %s to %s", ErrConflict, req.Repo, req.Number, original, req.OriginalRunID)
			}
			if original == "" {
				original = strings.TrimSpace(req.OriginalRunID)
				if original == "" {
					original = req.RunID
				}
			}
			head := deref(existingHead)
			if existingRun != req.RunID {
				if !req.FollowUp {
					return fmt.Errorf("%w: pull request %s#%d is linked to another run", ErrConflict, req.Repo, req.Number)
				}
				// A same-card follow-up run moves the link and its head forward.
				if req.HeadCommit != "" {
					if _, err := tx.Exec(ctx, `
						UPDATE claim_pull_requests
						SET run_id = $3, head_commit = $4, url = $5, linked_at = $6,
						    branch = $7, original_run_id = $8
						WHERE repo = $1 AND number = $2`,
						req.Repo, req.Number, req.RunID, req.HeadCommit, req.URL, now, branch, original,
					); err != nil {
						return fmt.Errorf("update pull request link for follow-up: %w", err)
					}
				} else {
					if _, err := tx.Exec(ctx, `
						UPDATE claim_pull_requests
						SET run_id = $3, url = $4, linked_at = $5,
						    branch = $6, original_run_id = $7
						WHERE repo = $1 AND number = $2`,
						req.Repo, req.Number, req.RunID, req.URL, now, branch, original,
					); err != nil {
						return fmt.Errorf("update pull request run for follow-up: %w", err)
					}
				}
				return nil
			}
			if head != "" && req.HeadCommit != "" && head != req.HeadCommit {
				return fmt.Errorf("%w: pull request head changed from %s to %s", ErrConflict, head, req.HeadCommit)
			}
			headCommit := head
			if headCommit == "" && req.HeadCommit != "" {
				headCommit = req.HeadCommit
			}
			if branch != existingBranch || original != existingOriginal || headCommit != head {
				if _, err := tx.Exec(ctx, `
					UPDATE claim_pull_requests
					SET head_commit = $3, branch = $4, original_run_id = $5
					WHERE repo = $1 AND number = $2`,
					req.Repo, req.Number, nullString(headCommit), branch, original,
				); err != nil {
					return fmt.Errorf("update pull request identity: %w", err)
				}
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read pull request link: %w", err)
		}
		original := strings.TrimSpace(req.OriginalRunID)
		if original == "" {
			original = req.RunID
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO claim_pull_requests (
				repo, number, card_key, run_id, url, head_commit, linked_at, branch, original_run_id
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			req.Repo, req.Number, claim.CardKey, req.RunID, req.URL,
			nullString(req.HeadCommit), now, strings.TrimSpace(req.Branch), original,
		); err != nil {
			return fmt.Errorf("insert pull request link: %w", err)
		}
		return nil
	})
}

// LookupPullRequest reads the card claim a pull request is linked to.
func (s *SQLStore) LookupPullRequest(ctx context.Context, repo string, number int64) (PullRequestRecord, bool, error) {
	if repo == "" || number <= 0 {
		return PullRequestRecord{}, false, fmt.Errorf("%w: repo and number are required", ErrInvalid)
	}
	var out PullRequestRecord
	var head *string
	err := s.db.QueryRow(ctx, `
		SELECT card_key, run_id, repo, number, url, head_commit, branch, original_run_id
		FROM claim_pull_requests
		WHERE repo = $1 AND number = $2`, repo, number,
	).Scan(&out.CardKey, &out.RunID, &out.Repo, &out.Number, &out.URL, &head, &out.Branch, &out.OriginalRunID)
	if errors.Is(err, pgx.ErrNoRows) {
		return PullRequestRecord{}, false, nil
	}
	if err != nil {
		return PullRequestRecord{}, false, fmt.Errorf("lookup pull request link: %w", err)
	}
	out.HeadCommit = deref(head)
	return out, true, nil
}

// LookupCardPullRequests returns the card's linked pull requests, newest
// linked first. It is bounded so one card cannot return an unbounded history.
func (s *SQLStore) LookupCardPullRequests(ctx context.Context, cardKey string) ([]PullRequestRecord, error) {
	if strings.TrimSpace(cardKey) == "" {
		return nil, fmt.Errorf("%w: card key is required", ErrInvalid)
	}
	rows, err := s.db.Query(ctx, `
		SELECT card_key, run_id, repo, number, url, head_commit, branch, original_run_id
		FROM claim_pull_requests
		WHERE card_key = $1
		ORDER BY linked_at DESC, number DESC
		LIMIT 16`, cardKey)
	if err != nil {
		return nil, fmt.Errorf("lookup card pull requests: %w", err)
	}
	defer rows.Close()
	var out []PullRequestRecord
	for rows.Next() {
		var record PullRequestRecord
		var head *string
		if err := rows.Scan(&record.CardKey, &record.RunID, &record.Repo, &record.Number,
			&record.URL, &head, &record.Branch, &record.OriginalRunID); err != nil {
			return nil, fmt.Errorf("scan card pull request: %w", err)
		}
		record.HeadCommit = deref(head)
		out = append(out, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read card pull requests: %w", err)
	}
	return out, nil
}

var _ CardPullRequestLookup = (*SQLStore)(nil)

// LiveRuns counts runs linked to the card that have not ended.
func (s *SQLStore) LiveRuns(ctx context.Context, cardKey string) (int, error) {
	var count int
	if err := s.db.QueryRow(ctx, `
		SELECT count(*) FROM claim_runs WHERE card_key = $1 AND ended_at IS NULL`,
		cardKey,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("count live claim runs: %w", err)
	}
	return count, nil
}

// LinkIssue maps an issue node to the card. A token, when supplied, is
// verified in the same transaction before the write.
func (s *SQLStore) LinkIssue(ctx context.Context, req IssueLink) error {
	if req.IssueNodeID == "" || req.CardKey == "" {
		return fmt.Errorf("%w: issue node and card are required", ErrInvalid)
	}
	now := req.Now.UTC()
	if req.Now.IsZero() {
		now = time.Now().UTC()
	}
	return postgres.InTx(ctx, s.db, func(tx pgx.Tx) error {
		if req.FencingToken != 0 {
			claim, found, err := lockClaim(ctx, tx, req.CardKey)
			if err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("%w: link issue %s", ErrStale, req.CardKey)
			}
			if err := verifyClaim(claim, VerifyRequest{
				CardKey: req.CardKey, FencingToken: req.FencingToken,
			}, now); err != nil {
				return err
			}
		}
		var existingCard string
		err := tx.QueryRow(ctx, `
			SELECT card_key FROM card_issues WHERE issue_node_id = $1`,
			req.IssueNodeID,
		).Scan(&existingCard)
		if err == nil {
			if existingCard != req.CardKey {
				return fmt.Errorf("%w: issue %s is mapped to another card", ErrConflict, req.IssueNodeID)
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read issue link: %w", err)
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO card_issues (
				issue_node_id, card_key, provider, project, item, repository, issue_url, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			req.IssueNodeID, req.CardKey, req.Provider, req.Project, req.Item,
			nullString(req.Repository), nullString(req.IssueURL), now,
		)
		if err != nil {
			return fmt.Errorf("insert issue link: %w", err)
		}
		return nil
	})
}

func linkIssueTx(ctx context.Context, q postgres.Querier, req IssueLink) error {
	if req.IssueNodeID == "" || req.CardKey == "" {
		return fmt.Errorf("%w: issue node and card are required", ErrInvalid)
	}
	now := req.Now.UTC()
	if req.Now.IsZero() {
		now = time.Now().UTC()
	}
	var existingCard string
	err := q.QueryRow(ctx, `
		SELECT card_key FROM card_issues WHERE issue_node_id = $1`,
		req.IssueNodeID,
	).Scan(&existingCard)
	if err == nil {
		if existingCard != req.CardKey {
			return fmt.Errorf("%w: issue %s is mapped to another card", ErrConflict, req.IssueNodeID)
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read issue link: %w", err)
	}
	if _, err := q.Exec(ctx, `
		INSERT INTO card_issues (
			issue_node_id, card_key, provider, project, item, repository, issue_url, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		req.IssueNodeID, req.CardKey, req.Provider, req.Project, req.Item,
		nullString(req.Repository), nullString(req.IssueURL), now,
	); err != nil {
		return fmt.Errorf("insert issue link: %w", err)
	}
	return nil
}

// LookupIssue returns the card mapped to an issue node.
func (s *SQLStore) LookupIssue(ctx context.Context, issueNodeID string) (IssueLink, bool, error) {
	if strings.TrimSpace(issueNodeID) == "" {
		return IssueLink{}, false, nil
	}
	var link IssueLink
	var repo, url *string
	err := s.db.QueryRow(ctx, `
		SELECT issue_node_id, card_key, provider, project, item, repository, issue_url
		FROM card_issues WHERE issue_node_id = $1`, issueNodeID,
	).Scan(&link.IssueNodeID, &link.CardKey, &link.Provider, &link.Project, &link.Item, &repo, &url)
	if errors.Is(err, pgx.ErrNoRows) {
		return IssueLink{}, false, nil
	}
	if err != nil {
		return IssueLink{}, false, fmt.Errorf("lookup issue link: %w", err)
	}
	link.Repository = deref(repo)
	link.IssueURL = deref(url)
	return link, true, nil
}

func (s *SQLStore) appendClaimDecision(ctx context.Context, q postgres.Querier, kind string, claim Claim, occurred time.Time) error {
	if s.ledger == nil {
		return nil
	}
	event := strings.TrimPrefix(kind, "claim_")
	outcome := map[string]any{
		"holder_kind": claim.Holder.Kind,
		"holder_id":   claim.Holder.ID,
		"state":       claim.State,
		"expires_at":  claim.ExpiresAt.UTC().Format(time.RFC3339Nano),
	}
	if claim.ReleasedAt != nil {
		outcome["released_at"] = claim.ReleasedAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.ledger.AppendTx(ctx, q, ledger.Entry{
		ID:              fmt.Sprintf("claim:%s:%d:%s", claim.CardKey, claim.FencingToken, event),
		Kind:            kind,
		OccurredAt:      occurred,
		CardKey:         claim.CardKey,
		CardProvider:    claim.Provider,
		CardProject:     claim.Project,
		CardItem:        claim.Item,
		ActorKind:       claim.Requester.Kind,
		ActorID:         claim.Requester.ID,
		ActorLogin:      claim.Requester.Login,
		ActorType:       claim.Requester.ActorType,
		ActorResolution: claim.Requester.Resolution,
		Outcome:         outcome,
		Why:             "claim " + event,
	})
	if err != nil {
		return fmt.Errorf("append %s decision: %w", kind, err)
	}
	return nil
}

func lockClaim(ctx context.Context, q postgres.Querier, cardKey string) (Claim, bool, error) {
	return queryClaim(ctx, q, claimColumns+` WHERE card_key = $1 FOR UPDATE`, cardKey)
}

func getClaim(ctx context.Context, q postgres.Querier, cardKey string) (Claim, bool, error) {
	return queryClaim(ctx, q, claimColumns+` WHERE card_key = $1`, cardKey)
}

func queryClaim(ctx context.Context, q postgres.Querier, query string, args ...any) (Claim, bool, error) {
	var c Claim
	var url, reqKind, reqID, reqLogin, reqActorType, reqResolution *string
	var releasedAt *time.Time
	err := q.QueryRow(ctx, query, args...).Scan(
		&c.CardKey, &c.ClaimID, &c.Provider, &c.Project, &c.Item, &url,
		&c.Holder.Kind, &c.Holder.ID,
		&reqKind, &reqID, &reqLogin, &reqActorType, &reqResolution,
		&c.FencingToken, &c.State, &c.AcquiredAt, &c.RenewedAt, &c.ExpiresAt, &releasedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Claim{}, false, nil
	}
	if err != nil {
		return Claim{}, false, fmt.Errorf("read claim: %w", err)
	}
	c.CardURL = deref(url)
	c.Requester = Requester{
		Kind: deref(reqKind), ID: deref(reqID), Login: deref(reqLogin),
		ActorType: deref(reqActorType), Resolution: deref(reqResolution),
	}
	if releasedAt != nil {
		t := *releasedAt
		c.ReleasedAt = &t
	}
	return c, true, nil
}

func verifyClaim(claim Claim, req VerifyRequest, now time.Time) error {
	if !claim.Active(now) {
		return fmt.Errorf("%w: %s is %s", ErrStale, claim.CardKey, claim.State)
	}
	if claim.FencingToken != req.FencingToken {
		return fmt.Errorf("%w: %s token %d, want %d", ErrStale, claim.CardKey, req.FencingToken, claim.FencingToken)
	}
	if req.ClaimID != "" && claim.ClaimID != req.ClaimID {
		return fmt.Errorf("%w: %s claim id mismatch", ErrStale, claim.CardKey)
	}
	if req.Holder != nil && claim.Holder != *req.Holder {
		return fmt.Errorf("%w: %s holder mismatch", ErrStale, claim.CardKey)
	}
	return nil
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// IsZero reports whether no requester fields are set.
func (r Requester) IsZero() bool {
	return r.Kind == "" && r.ID == "" && r.Login == ""
}
