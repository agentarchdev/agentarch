package runcreate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// DefaultQueueDispatchInterval is how often the control plane checks queued
// runs.
const DefaultQueueDispatchInterval = 15 * time.Second

// DispatchQueued starts queued runs oldest first while their pinned workspace
// and repository limits allow a slot. A run only starts once: StartQueued is
// transactional, and a losing dispatcher deletes the key it minted.
func (s *Service) DispatchQueued(ctx context.Context) (int, error) {
	queueStore, ok := s.deps.Store.(runs.QueueStore)
	if !ok {
		return 0, nil
	}
	queued, err := queueStore.ListQueued(ctx)
	if err != nil {
		return 0, fmt.Errorf("list queued runs: %w", err)
	}
	s.publishQueueMetrics(queued, time.Now().UTC())
	started := 0
	for _, run := range queued {
		if ctx.Err() != nil {
			break
		}
		if run.Queued == nil {
			s.failQueued(ctx, run, nil, "queued run has no pinned dispatch payload")
			continue
		}
		spec := *run.Queued
		admitted, err := queueStore.AdmitQueued(ctx, run.ID, spec.Concurrency)
		if err != nil {
			if s.deps.Logger != nil {
				s.deps.Logger.Warn("queued run admission check failed", "run_id", run.ID, "error", err)
			}
			continue
		}
		if !admitted {
			continue
		}
		if s.deps.Claims != nil && spec.CardKey != "" && spec.FencingToken != 0 {
			if _, err := s.deps.Claims.Verify(ctx, cardclaim.VerifyRequest{
				CardKey:      spec.CardKey,
				ClaimID:      run.ClaimID,
				FencingToken: spec.FencingToken,
			}); err != nil {
				if errors.Is(err, cardclaim.ErrStale) || errors.Is(err, cardclaim.ErrNotFound) || errors.Is(err, cardclaim.ErrInvalid) {
					s.failQueued(ctx, run, err, "card_claim_stale: the card claim token is stale before queue dispatch")
					continue
				}
				if s.deps.Logger != nil {
					s.deps.Logger.Warn("queued run claim verify failed", "run_id", run.ID, "error", err)
				}
				continue
			}
		}
		generated, err := s.deps.Keys.Generate(ctx, litellm.GenerateRequest{
			Alias:     run.KeyAlias,
			UserID:    run.RequestedBy.UserID(run.WorkspaceID),
			Models:    []string{run.Model},
			MaxBudget: run.BudgetUSD,
			Duration:  spec.KeyDuration,
		})
		if err != nil {
			if s.deps.Logger != nil {
				s.deps.Logger.Warn("queue dispatch key mint failed", "run_id", run.ID, "error", err)
			}
			continue
		}
		updated, claimed, err := queueStore.StartQueued(ctx, run.ID, generated.Key, spec.Concurrency, time.Now().UTC())
		if err != nil {
			s.revokeQueuedKey(ctx, generated.Key, run.ID)
			if s.deps.Logger != nil {
				s.deps.Logger.Warn("queued run start claim failed", "run_id", run.ID, "error", err)
			}
			continue
		}
		if !claimed {
			s.revokeQueuedKey(ctx, generated.Key, run.ID)
			continue
		}
		startReq := runs.StartRequest{
			Run:             updated,
			Namespace:       spec.Namespace,
			Timeout:         spec.Timeout,
			Board:           spec.Board,
			HumanColumns:    append([]string(nil), spec.HumanColumns...),
			RequiredChecks:  append([]string(nil), spec.RequiredChecks...),
			ApprovalTimeout: spec.ApprovalTimeout,
			SkillsConfigMap: spec.SkillsConfigMap,
			MCPServers:      spec.MCPServers,
			Repository:      updated.Repository,
			Lessons:         append([]lesson.Selected(nil), spec.Lessons...),
			CardKey:         spec.CardKey,
			FencingToken:    spec.FencingToken,
			Branch:          updated.Branch,
			PRUpdate:        updated.PRUpdate,
			PRFeedback:      updated.PRFeedback,
			Feedback:        updated.Feedback,
		}
		if err := s.deps.Workflow.Start(ctx, startReq); err != nil {
			s.revokeQueuedKey(ctx, generated.Key, run.ID)
			updated.Queued = run.Queued
			s.failQueued(ctx, updated, err, "could not start queued run workflow: "+err.Error())
			continue
		}
		dispatchedAt := time.Now().UTC()
		wait := dispatchedAt.Sub(run.CreatedAt)
		if wait < 0 {
			wait = 0
		}
		s.deps.Metrics.RunQueueWait(wait)
		s.recordQueueDispatch(ctx, run, spec.CardKey, dispatchedAt, wait)
		started++
	}
	if started > 0 {
		if remaining, listErr := queueStore.ListQueued(ctx); listErr == nil {
			s.publishQueueMetrics(remaining, time.Now().UTC())
		}
	}
	return started, nil
}

func (s *Service) publishQueueMetrics(queued []runs.Run, now time.Time) {
	oldest := time.Duration(0)
	if len(queued) > 0 {
		oldest = now.Sub(queued[0].CreatedAt)
		if oldest < 0 {
			oldest = 0
		}
	}
	s.deps.Metrics.RunQueue(len(queued), oldest)
}

func (s *Service) recordQueueDispatch(ctx context.Context, run runs.Run, cardKey string, at time.Time, wait time.Duration) {
	if s.deps.Decisions == nil {
		return
	}
	if _, err := s.deps.Decisions.Append(ctx, ledger.Entry{
		ID:          "run:" + run.ID + ":queue_dispatched",
		Kind:        "queue_dispatched",
		OccurredAt:  at,
		CardKey:     cardKey,
		RunID:       run.ID,
		Outcome:     map[string]any{"wait_seconds": wait.Seconds(), "status": "pending"},
		SourceRunID: run.ID,
	}); err != nil && s.deps.Logger != nil {
		s.deps.Logger.Warn("record queue dispatch decision failed", "run_id", run.ID, "error", err)
	}
}

func (s *Service) revokeQueuedKey(ctx context.Context, key, runID string) {
	if err := s.deps.Keys.Delete(context.WithoutCancel(ctx), key); err != nil && s.deps.Logger != nil {
		s.deps.Logger.Warn("revoke queued dispatch key failed", "run_id", runID, "error", err)
	}
}

func (s *Service) failQueued(ctx context.Context, run runs.Run, cause error, message string) {
	// Keep a non-nil dispatch marker so a run that never started a workflow
	// stays readable through the projection's not-found fallback.
	if run.Queued == nil {
		run.Queued = &runs.QueuedDispatch{}
	}
	run.Status = runs.StatusFailed
	run.UpdatedAt = time.Now().UTC()
	run.Error = &message
	if err := s.deps.Store.Update(ctx, run); err != nil && s.deps.Logger != nil {
		s.deps.Logger.Warn("mark queued run failed", "run_id", run.ID, "error", errors.Join(cause, err))
	}
	s.endFailedClaimRun(ctx, run.ID)
}

// RunQueueDispatcher periodically dispatches queued runs until ctx ends.
func (s *Service) RunQueueDispatcher(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultQueueDispatchInterval
	}
	dispatch := func() {
		if n, err := s.DispatchQueued(ctx); err != nil {
			if s.deps.Logger != nil {
				s.deps.Logger.Warn("run queue dispatch failed", "error", err)
			}
		} else if n > 0 && s.deps.Logger != nil {
			s.deps.Logger.Info("queued runs dispatched", "count", n)
		}
	}
	dispatch()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			dispatch()
		}
	}
}
