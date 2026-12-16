package cardworkflow

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/postgres"
	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

// A database upgraded from migration 0002 already holds linked pull requests
// with no recorded branch/original-run identity. Migration 0003 must backfill
// them from the linked run so PR feedback keeps resolving those links instead
// of silently ignoring them as branch_mismatch.
func TestMigration0003BackfillsExistingLinkedPullRequestsForFeedbackResolution(t *testing.T) {
	db := pgtest.New(t)
	ctx := context.Background()
	migrations, err := postgres.Migrations()
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	if len(migrations) < 3 {
		t.Fatalf("migrations = %d, want at least 3", len(migrations))
	}
	// Build a 0001/0002 database without applying 0003, recording the two
	// applied versions the way Apply does so Apply runs only the pending 0003.
	if err := postgres.InTx(ctx, db.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `CREATE TABLE schema_migrations (
			version text PRIMARY KEY,
			applied_at timestamptz NOT NULL DEFAULT now()
		)`); err != nil {
			return err
		}
		applied := 0
		for _, migration := range migrations {
			n, err := postgres.ParseVersion(migration.Version)
			if err != nil {
				return err
			}
			if n >= 3 {
				break
			}
			if _, err := tx.Exec(ctx, migration.SQL); err != nil {
				return fmt.Errorf("apply %s: %w", migration.Version, err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, migration.Version); err != nil {
				return err
			}
			applied++
		}
		if applied != 2 {
			return fmt.Errorf("applied %d pre-0003 migrations, want 2", applied)
		}
		return nil
	}); err != nil {
		t.Fatalf("prepare 0002 database: %v", err)
	}

	cardKey := "card-ws-7-PVTI_1"
	repo := "agentarchdev/agentarch"
	number := int64(7)
	runID := "run-original"
	branch := "agentarch/run-" + runID
	headSHA := strings.Repeat("a", 40)
	url := "https://github.com/agentarchdev/agentarch/pull/7"
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO card_claims (
			card_key, claim_id, card_provider, card_project, card_item,
			holder_kind, holder_id, fencing_token, state,
			acquired_at, renewed_at, expires_at
		) VALUES (
			$1, $1, 'github', '7', 'PVTI_1',
			'card', $1, 1, 'active',
			now(), now(), now() + interval '1 hour'
		)`, cardKey); err != nil {
		t.Fatalf("insert pre-0003 claim: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO claim_pull_requests (
			repo, number, card_key, run_id, url, head_commit, linked_at
		) VALUES ($1, $2, $3, $4, $5, NULL, now())`,
		repo, number, cardKey, runID, url,
	); err != nil {
		t.Fatalf("insert pre-0003 pull request link: %v", err)
	}

	if err := postgres.Apply(ctx, db.Pool); err != nil {
		t.Fatalf("apply pending migration 0003: %v", err)
	}
	var gotBranch, gotOriginal string
	if err := db.Pool.QueryRow(ctx, `
		SELECT branch, original_run_id FROM claim_pull_requests
		WHERE repo = $1 AND number = $2`, repo, number,
	).Scan(&gotBranch, &gotOriginal); err != nil {
		t.Fatalf("read backfilled claim_pull_requests row: %v", err)
	}
	if gotBranch != branch || gotOriginal != runID {
		t.Fatalf("backfilled branch=%q original_run_id=%q, want %q %q", gotBranch, gotOriginal, branch, runID)
	}

	store := cardclaim.New(db.Pool, nil)
	record, found, err := store.LookupPullRequest(ctx, repo, number)
	if err != nil || !found {
		t.Fatalf("LookupPullRequest after 0003: found=%v err=%v", found, err)
	}
	if record.Branch != branch || record.OriginalRunID != runID || record.RunID != runID {
		t.Fatalf("lookup record = %+v, want branch %q original %q run %q", record, branch, runID, runID)
	}

	// The backfilled link now passes the same positive link proof and state
	// resolution PR feedback uses.
	acts := &Activities{
		Claims: store,
		PRReader: &fakePRReader{state: PRState{
			State: "open", HeadSHA: headSHA, HeadRef: branch, URL: url,
		}},
	}
	resolved, err := acts.ResolvePRFeedback(ctx, ResolvePRFeedbackRequest{
		Card:          CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"},
		ClaimID:       cardKey,
		Workspace:     "ws",
		Repository:    repo,
		Number:        int(number),
		HeadSHA:       headSHA,
		Branch:        branch,
		OriginalRunID: runID,
	})
	if err != nil {
		t.Fatalf("ResolvePRFeedback after 0003: %v", err)
	}
	if resolved.Status != PRStatusOpen || resolved.RunID != runID || resolved.Number != int(number) {
		t.Fatalf("ResolvePRFeedback = %+v, want open run %q PR %d after backfill", resolved, runID, number)
	}
}
