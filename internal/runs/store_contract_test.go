package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
	"github.com/agentarchdev/agentarch/internal/principal"
)

// forEachStore runs a shared contract test against the in-memory store and,
// when TEST_DATABASE_URL is set, the Postgres store in an isolated schema.
func forEachStore(t *testing.T, fn func(t *testing.T, store Store)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) { fn(t, NewMemoryStore()) })
	t.Run("postgres", func(t *testing.T) {
		db := pgtest.New(t)
		db.Migrate(t)
		fn(t, NewPostgresStore(db.Pool))
	})
}

func contractRun(id, workspace string) Run {
	created := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	message := "agent failed"
	return Run{
		ID:             id,
		WorkspaceID:    workspace,
		ProjectID:      "proj-1",
		SpecID:         "spec-1",
		Agent:          "coder",
		Model:          "test-model",
		Status:         StatusPending,
		KeyAlias:       "run-" + id,
		PodName:        "run-" + id,
		TraceID:        "trace-1",
		BudgetUSD:      2.5,
		ExternalRef:    &ExternalRef{Provider: "github", Board: "7", Item: "PVTI_1"},
		Parent:         "card-parent",
		Stage:          "development",
		Role:           "writer",
		ClaimID:        "claim-1",
		Attempt:        2,
		Error:          &message,
		TimeoutSeconds: 1800,
		ConfigSource:   &ConfigSource{Repository: "agentarchdev/agentarch", Commit: "abc123"},
		ApprovedBy:     "alice",
		RequestedBy: principal.Principal{
			Kind: principal.KindMember, ID: "member-1", Login: "alice",
			ActorType: principal.ActorUser, Resolution: principal.ResolutionWorkspaceMember,
		},
		ConfigVersion: "v1",
		ModelSource:   "agent",
		Compute:       "ephemeral",
		CreatedAt:     created,
		UpdatedAt:     created,
		Definition: AgentConfig{
			Name: "coder", Runtime: "coding", Image: "ghcr.io/agentarchdev/agentarch/coding@sha256:abc",
			TeamImage: true, Model: "test-model", Compute: "ephemeral",
			Skills: []string{"go"}, Instructions: "be careful",
			Env:  []EnvVar{{Name: "A", Value: "b"}, {Name: "SECRET", SecretName: "s", SecretKey: "k"}},
			Kind: "coding", MaxExecutionSeconds: 2400,
			Resources: &Resources{
				Requests: ResourceList{CPU: "500m", Memory: "1Gi"},
				Limits:   ResourceList{CPU: "2", Memory: "4Gi", EphemeralStorage: "8Gi"},
			},
			Checks: []string{"go test ./..."},
			Lessons: []lesson.Selected{{
				Lesson: lesson.Lesson{ID: "L-1", Workspace: workspace, Role: "writer", Text: "prefer tests"},
				Ref:    lesson.LessonRef{ID: "L-1", Digest: "digest"},
				Text:   "prefer tests",
			}},
		},
		PullRequest: &PullRequest{URL: "https://example.test/pr/1", Number: 1, Branch: "agentarch/run-" + id, HeadCommit: "head"},
		Lessons:     []lesson.LessonRef{{ID: "L-1", Digest: "digest", SourceURL: "https://example.test/review/1"}},
		TargetRunID: "run-target", TargetCommit: "deadbeef",
		TargetPullRequest: &PullRequest{URL: "https://example.test/pr/2", Number: 2},
		Verification:      &VerificationResult{Result: "passed", Findings: json.RawMessage(`[{"message":"ok"}]`)},
		PlanSummary:       "plan",
		TaskTitles:        []string{"task one", "task two"},
		BriefDigest:       "brief",
		TurnReason:        "because",
		Branch:            "agentarch/run-prev",
		PRUpdate:          true,
		PRFeedback: &PRFeedback{
			Number: 1, Source: FeedbackSourceCheckRun, Repository: "agentarchdev/agentarch",
			PullRequestNumber: 2, Branch: "agentarch/run-prev", HeadSHA: "sha",
			CheckName: "test", CheckConclusion: "failure", Text: "fix it",
		},
	}
}

func assertRunEqual(t *testing.T, got, want Run) {
	t.Helper()
	gotJSON, err := encodeRun(got)
	if err != nil {
		t.Fatalf("encode got run: %v", err)
	}
	wantJSON, err := encodeRun(want)
	if err != nil {
		t.Fatalf("encode want run: %v", err)
	}
	if !reflect.DeepEqual(gotJSON, wantJSON) {
		t.Fatalf("run mismatch:\n got: %s\nwant: %s", gotJSON, wantJSON)
	}
}

func TestStoreContractRoundTripReplayConflictUpdateAndCleanup(t *testing.T) {
	forEachStore(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		run := contractRun("run-contract-1", "ws-1")
		mintCalls := 0
		mint := func(context.Context) (string, error) {
			mintCalls++
			return "sk-contract-secret-1", nil
		}

		created, err := store.Create(ctx, run, "idem-contract", "hash-contract", mint)
		if err != nil {
			t.Fatalf("Create() unexpected error: %v", err)
		}
		if created.Replayed || !created.Stored {
			t.Fatalf("Create() = replayed:%v stored:%v, want new stored creation", created.Replayed, created.Stored)
		}
		if created.Key != "sk-contract-secret-1" {
			t.Fatalf("Create() key = %q", created.Key)
		}
		if mintCalls != 1 {
			t.Fatalf("mint calls = %d, want 1", mintCalls)
		}

		got, err := store.Get(ctx, run.ID)
		if err != nil {
			t.Fatalf("Get() unexpected error: %v", err)
		}
		assertRunEqual(t, got, run)
		if key, err := store.Key(ctx, run.ID); err != nil || key != created.Key {
			t.Fatalf("Key() = %q, %v, want %q", key, err, created.Key)
		}

		replayed, found, err := store.Replay(ctx, "idem-contract", "hash-contract")
		if err != nil || !found {
			t.Fatalf("Replay() = found:%v err:%v, want found", found, err)
		}
		if !replayed.Replayed || !replayed.Stored || replayed.Key != created.Key || replayed.Run.ID != run.ID {
			t.Fatalf("Replay() creation = %+v", replayed)
		}
		if _, _, err := store.Replay(ctx, "idem-contract", "different-hash"); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("Replay() conflict error = %v, want ErrIdempotencyConflict", err)
		}

		again, err := store.Create(ctx, contractRun("run-ignored", "ws-1"), "idem-contract", "hash-contract", mint)
		if err != nil {
			t.Fatalf("Create() replay unexpected error: %v", err)
		}
		if !again.Replayed || again.Run.ID != run.ID || again.Key != created.Key {
			t.Fatalf("Create() replay = %+v, want stored run and key", again)
		}
		if _, err := store.Create(ctx, contractRun("run-conflict", "ws-1"), "idem-contract", "different-hash", mint); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("Create() conflict error = %v, want ErrIdempotencyConflict", err)
		}
		if mintCalls != 1 {
			t.Fatalf("mint calls = %d, want 1 after replays and conflicts", mintCalls)
		}

		// Reads never carry the virtual key; only Key returns it.
		all, err := store.All(ctx)
		if err != nil || len(all) != 1 || all[0].ID != run.ID {
			t.Fatalf("All() = %+v, %v", all, err)
		}
		for _, value := range []any{got, all} {
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatalf("json.Marshal read: %v", err)
			}
			if strings.Contains(string(raw), created.Key) {
				t.Fatalf("read response leaked virtual key: %s", raw)
			}
		}

		updated := got
		updated.Status = StatusSucceeded
		updated.UpdatedAt = updated.CreatedAt.Add(time.Minute)
		updated.Verification = &VerificationResult{Result: "failed", Findings: json.RawMessage(`{"failed":true}`)}
		if err := store.Update(ctx, updated); err != nil {
			t.Fatalf("Update() unexpected error: %v", err)
		}
		afterUpdate, err := store.Get(ctx, run.ID)
		if err != nil {
			t.Fatalf("Get() after Update error: %v", err)
		}
		assertRunEqual(t, afterUpdate, updated)
		if key, err := store.Key(ctx, run.ID); err != nil || key != created.Key {
			t.Fatalf("Key() after Update = %q, %v, want unchanged key", key, err)
		}

		if err := store.Update(ctx, contractRun("missing-run", "ws-1")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Update(missing) error = %v, want ErrNotFound", err)
		}
		if _, err := store.Get(ctx, "missing-run"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get(missing) error = %v, want ErrNotFound", err)
		}
		if _, err := store.Key(ctx, "missing-run"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Key(missing) error = %v, want ErrNotFound", err)
		}

		if err := store.Discard(ctx, run.ID, "idem-contract"); err != nil {
			t.Fatalf("Discard() unexpected error: %v", err)
		}
		if _, err := store.Get(ctx, run.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get() after Discard error = %v, want ErrNotFound", err)
		}
		if _, err := store.Key(ctx, run.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Key() after Discard error = %v, want ErrNotFound", err)
		}
		if _, found, err := store.Replay(ctx, "idem-contract", "hash-contract"); err != nil || found {
			t.Fatalf("Replay() after Discard = found:%v err:%v, want no outcome", found, err)
		}
		if err := store.Discard(ctx, "unknown-run", "unknown-key"); err != nil {
			t.Fatalf("Discard(unknown) error = %v, want nil", err)
		}
		retry, err := store.Create(ctx, contractRun("run-contract-2", "ws-1"), "idem-contract", "hash-contract", func(context.Context) (string, error) {
			return "sk-contract-secret-2", nil
		})
		if err != nil {
			t.Fatalf("Create() after Discard unexpected error: %v", err)
		}
		if retry.Replayed || retry.Key != "sk-contract-secret-2" || retry.Run.ID != "run-contract-2" {
			t.Fatalf("Create() after Discard = %+v, want fresh run and key", retry)
		}

		// ReleaseIdempotency removes only the outcome, keeping run and key.
		if err := store.ReleaseIdempotency(ctx, retry.Run.ID, "idem-contract"); err != nil {
			t.Fatalf("ReleaseIdempotency() unexpected error: %v", err)
		}
		if _, err := store.Get(ctx, retry.Run.ID); err != nil {
			t.Fatalf("Get() after ReleaseIdempotency error = %v", err)
		}
		if key, err := store.Key(ctx, retry.Run.ID); err != nil || key != retry.Key {
			t.Fatalf("Key() after ReleaseIdempotency = %q, %v, want %q", key, err, retry.Key)
		}
		if _, found, err := store.Replay(ctx, "idem-contract", "hash-contract"); err != nil || found {
			t.Fatalf("Replay() after ReleaseIdempotency = found:%v err:%v, want no outcome", found, err)
		}
		fresh, err := store.Create(ctx, contractRun("run-contract-3", "ws-1"), "idem-contract", "hash-contract", func(context.Context) (string, error) {
			return "sk-contract-secret-3", nil
		})
		if err != nil {
			t.Fatalf("Create() after ReleaseIdempotency unexpected error: %v", err)
		}
		if fresh.Replayed || fresh.Key != "sk-contract-secret-3" || fresh.Run.ID != "run-contract-3" {
			t.Fatalf("Create() after ReleaseIdempotency = %+v, want fresh run and key", fresh)
		}
		if key, err := store.Key(ctx, retry.Run.ID); err != nil || key != retry.Key {
			t.Fatalf("old run key after ReleaseIdempotency = %q, %v, want %q", key, err, retry.Key)
		}
	})
}

func TestStoreContractRecoversDanglingIdempotency(t *testing.T) {
	forEachStore(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		run := contractRun("run-dangling-1", "ws-1")
		if _, err := store.Create(ctx, run, "idem-dangling", "hash", func(context.Context) (string, error) {
			return "sk-dangling-1", nil
		}); err != nil {
			t.Fatalf("Create() unexpected error: %v", err)
		}
		// A partial cleanup leaves the idempotency record pointing at a run
		// that no longer exists.
		if err := store.Discard(ctx, run.ID, "another-key"); err != nil {
			t.Fatalf("Discard() unexpected error: %v", err)
		}
		next, err := store.Create(ctx, contractRun("run-dangling-2", "ws-1"), "idem-dangling", "hash", func(context.Context) (string, error) {
			return "sk-dangling-2", nil
		})
		if err != nil {
			t.Fatalf("Create() after dangling record error = %v", err)
		}
		if next.Replayed || next.Key != "sk-dangling-2" || next.Run.ID != "run-dangling-2" {
			t.Fatalf("Create() after dangling record = %+v, want a fresh run", next)
		}
	})
}

func TestStoreContractConcurrentCreateMintsOnce(t *testing.T) {
	forEachStore(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		const callers = 6
		var mintCalls atomic.Int32
		start := make(chan struct{})
		results := make([]Creation, callers)
		errs := make([]error, callers)
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				results[i], errs[i] = store.Create(
					ctx,
					contractRun(fmt.Sprintf("run-race-%d", i), "ws-1"),
					"idem-race",
					"hash-race",
					func(context.Context) (string, error) {
						n := mintCalls.Add(1)
						time.Sleep(25 * time.Millisecond)
						return fmt.Sprintf("sk-race-%d", n), nil
					},
				)
			}(i)
		}
		close(start)
		wg.Wait()
		if mintCalls.Load() != 1 {
			t.Fatalf("mint calls = %d, want 1", mintCalls.Load())
		}
		runID := results[0].Run.ID
		key := results[0].Key
		replayed := 0
		for i := range results {
			if errs[i] != nil {
				t.Fatalf("caller %d error = %v", i, errs[i])
			}
			if results[i].Run.ID != runID || results[i].Key != key {
				t.Fatalf("caller %d creation = %+v, want run %q key %q", i, results[i], runID, key)
			}
			if !results[i].Stored {
				t.Fatalf("caller %d Stored = false, want true", i)
			}
			if results[i].Replayed {
				replayed++
			}
		}
		if replayed != callers-1 {
			t.Fatalf("replayed creations = %d, want %d", replayed, callers-1)
		}
	})
}
