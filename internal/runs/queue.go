package runs

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/mcpconfig"
)

// QueuedDispatch is the pinned input needed to dispatch a queued run once a
// concurrency slot is free. It carries no credential.
type QueuedDispatch struct {
	Namespace       string
	Timeout         time.Duration
	Board           *BoardConfig
	HumanColumns    []string
	RequiredChecks  []string
	ApprovalTimeout time.Duration
	SkillsConfigMap string
	MCPServers      map[string]mcpconfig.Server
	Lessons         []lesson.Selected
	CardKey         string
	FencingToken    int64
	KeyDuration     time.Duration
	Concurrency     ConcurrencyLimits
}

// QueueStore is the optional durable queue capability of a Store. Stores that
// do not implement it keep the old 409 concurrency refusal behavior.
type QueueStore interface {
	// Queue persists a run as queued without minting a key and completes the
	// idempotency decision.
	Queue(ctx context.Context, r Run, idempotencyKey, requestHash string) (Creation, error)
	// ListQueued returns queued runs oldest first.
	ListQueued(ctx context.Context) ([]Run, error)
	// AdmitQueued reports whether the pinned limits currently allow the queued
	// run to start. It is a pre-check; StartQueued enforces the cap atomically.
	AdmitQueued(ctx context.Context, runID string, limits ConcurrencyLimits) (bool, error)
	// StartQueued atomically moves a queued run to pending and stores its key
	// when the workspace and repository limits still allow a slot.
	StartQueued(ctx context.Context, runID, key string, limits ConcurrencyLimits, now time.Time) (Run, bool, error)
}

// Queue implements QueueStore.
func (s *MemoryStore) Queue(ctx context.Context, r Run, idempotencyKey, requestHash string) (Creation, error) {
	if err := ctx.Err(); err != nil {
		return Creation{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if creation, found, err := s.replayLocked(idempotencyKey, requestHash); err != nil || found {
		return creation, err
	}
	r.Status = StatusQueued
	s.runs[r.ID] = &record{run: r, key: ""}
	s.idempotency[idempotencyKey] = &idempotencyRecord{
		runID:       r.ID,
		key:         "",
		requestHash: requestHash,
	}
	return Creation{Run: r, Stored: true}, nil
}

// ListQueued implements QueueStore.
func (s *MemoryStore) ListQueued(_ context.Context) ([]Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Run, 0)
	for _, stored := range s.runs {
		if stored.run.Status == StatusQueued {
			out = append(out, stored.run)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// AdmitQueued implements QueueStore.
func (s *MemoryStore) AdmitQueued(_ context.Context, runID string, limits ConcurrencyLimits) (bool, error) {
	if !limits.Enabled() {
		return true, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.runs[runID]
	if !ok || stored.run.Status != StatusQueued {
		return false, nil
	}
	return memoryConcurrencyLimit(s.runs, stored.run, limits) == nil, nil
}

// StartQueued implements QueueStore.
func (s *MemoryStore) StartQueued(
	_ context.Context, runID, key string, limits ConcurrencyLimits, now time.Time,
) (Run, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.runs[runID]
	if !ok || stored.run.Status != StatusQueued {
		return Run{}, false, nil
	}
	if err := memoryConcurrencyLimit(s.runs, stored.run, limits); err != nil {
		return Run{}, false, nil
	}
	if strings.TrimSpace(key) == "" {
		return Run{}, false, fmt.Errorf("runs: queued dispatch requires a key")
	}
	stored.key = key
	stored.run.Status = StatusPending
	stored.run.UpdatedAt = now.UTC()
	stored.run.Queued = nil
	if existing, ok := s.idempotencyForRun(runID); ok {
		existing.key = key
	}
	return stored.run, true, nil
}

func (s *MemoryStore) idempotencyForRun(runID string) (*idempotencyRecord, bool) {
	for _, existing := range s.idempotency {
		if existing.runID == runID {
			return existing, true
		}
	}
	return nil, false
}

func memoryConcurrencyLimit(runs map[string]*record, target Run, limits ConcurrencyLimits) error {
	if !limits.Enabled() {
		return nil
	}
	kind := target.Definition.Kind
	repo := strings.ToLower(strings.TrimSpace(target.Repository))
	var total, nonVerify, repoCount int
	for _, stored := range runs {
		if stored.run.WorkspaceID != target.WorkspaceID {
			continue
		}
		switch stored.run.Status {
		case StatusPending, StatusRunning, StatusWaitingForApproval:
		default:
			continue
		}
		total++
		if stored.run.Definition.Kind != "verify" {
			nonVerify++
		}
		if repo != "" && strings.ToLower(strings.TrimSpace(stored.run.Repository)) == repo {
			repoCount++
		}
	}
	if limits.MaxRuns > 0 {
		if kind == "verify" {
			if total >= limits.MaxRuns {
				return &ConcurrencyLimitError{Scope: ConcurrencyScopeWorkspace, Live: total, Limit: limits.MaxRuns, Reserved: limits.ReservedVerifyRuns, Kind: kind}
			}
		} else {
			limit := limits.MaxRuns - limits.ReservedVerifyRuns
			if limit <= 0 || nonVerify >= limit {
				return &ConcurrencyLimitError{Scope: ConcurrencyScopeWorkspace, Live: nonVerify, Limit: limit, Reserved: limits.ReservedVerifyRuns, Kind: kind}
			}
		}
	}
	if limits.MaxRunsPerRepository > 0 && repo != "" && repoCount >= limits.MaxRunsPerRepository {
		return &ConcurrencyLimitError{Scope: ConcurrencyScopeRepository, Live: repoCount, Limit: limits.MaxRunsPerRepository, Kind: kind}
	}
	return nil
}
