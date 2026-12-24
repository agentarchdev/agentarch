package prconflict

import (
	"context"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

func TestPostgresSourceReadsRecentLinkedPullRequests(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO runs (run_id, workspace_id, kind, status, payload, created_at, updated_at)
		VALUES ('run-1', 'ws', 'coding', 'succeeded', '{}'::jsonb, $1, $1)`, base); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO card_claims (card_key, claim_id, card_provider, card_project, card_item,
		  holder_kind, holder_id, fencing_token, state, acquired_at, renewed_at, expires_at)
		VALUES ('card-a', 'claim-a', 'github', '7', 'PVTI_1', 'card', 'claim-a', 1, 'active', $1, $1, $2)`,
		base, base.Add(time.Hour)); err != nil {
		t.Fatalf("insert claim: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO claim_pull_requests (repo, number, card_key, run_id, url, head_commit, linked_at, branch, original_run_id)
		VALUES ('owner/repo', 7, 'card-a', 'run-1', 'https://github.com/owner/repo/pull/7',
		        'abc', $1, 'agentarch/run-run-1', 'run-1')`, base); err != nil {
		t.Fatalf("insert link: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO claim_pull_requests (repo, number, card_key, run_id, url, head_commit, linked_at, branch, original_run_id)
		VALUES ('owner/repo', 8, 'card-a', 'run-1', 'https://github.com/owner/repo/pull/8',
		        'def', $1, 'agentarch/run-run-1', 'run-1')`, base.Add(-48*time.Hour)); err != nil {
		t.Fatalf("insert old link: %v", err)
	}
	source := NewPostgresSource(db.Pool)
	links, err := source.RecentLinkedPullRequests(ctx, base.Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("RecentLinkedPullRequests: %v", err)
	}
	if len(links) != 1 {
		t.Fatalf("links = %+v, want one recent link", links)
	}
	link := links[0]
	if link.Workspace != "ws" || link.CardKey != "card-a" || link.Repo != "owner/repo" ||
		link.Number != 7 || link.Branch != "agentarch/run-run-1" || link.OriginalRunID != "run-1" {
		t.Fatalf("link = %+v", link)
	}
}
