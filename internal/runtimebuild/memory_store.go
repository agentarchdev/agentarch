package runtimebuild

import (
	"context"
	"sort"
	"sync"
	"time"
)

// MemoryStore is an in-memory Store for unit tests and local development. It
// clones records in and out so callers cannot mutate stored state.
type memoryIdempotency struct {
	buildID     string
	requestHash string
}

type MemoryStore struct {
	mu         sync.Mutex
	builds     map[string]Build
	order      []string
	idem       map[string]memoryIdempotency
	base       BaseState
	sweepOwner string
	sweepUntil time.Time
}

// NewMemoryStore returns an empty store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{builds: map[string]Build{}, idem: map[string]memoryIdempotency{}}
}

func cloneBuild(b Build) Build {
	copy := b
	copy.Platforms.Requested = append([]string(nil), b.Platforms.Requested...)
	copy.Platforms.Actual = append([]string(nil), b.Platforms.Actual...)
	copy.StageHistory = append([]StageEvent(nil), b.StageHistory...)
	if b.Image.PlatformDigests != nil {
		copy.Image.PlatformDigests = make(map[string]string, len(b.Image.PlatformDigests))
		for k, v := range b.Image.PlatformDigests {
			copy.Image.PlatformDigests[k] = v
		}
	}
	if b.Failure != nil {
		failure := *b.Failure
		if b.Failure.Step != nil {
			step := *b.Failure.Step
			failure.Step = &step
		}
		copy.Failure = &failure
	}
	cloneTime := func(t *time.Time) *time.Time {
		if t == nil {
			return nil
		}
		v := *t
		return &v
	}
	copy.DispatchStartedAt = cloneTime(b.DispatchStartedAt)
	copy.BuiltAt = cloneTime(b.BuiltAt)
	copy.PollAfter = cloneTime(b.PollAfter)
	copy.LeaseUntil = cloneTime(b.LeaseUntil)
	copy.TerminalAt = cloneTime(b.TerminalAt)
	if copy.Platforms.Requested == nil {
		copy.Platforms.Requested = []string{}
	}
	if copy.StageHistory == nil {
		copy.StageHistory = []StageEvent{}
	}
	return copy
}

func (m *MemoryStore) CreateBuild(_ context.Context, prepared PreparedBuild, idempotencyKey string, now time.Time) (Build, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if alias, ok := m.idem[idempotencyKey]; ok {
		if alias.requestHash != prepared.RequestHash {
			return Build{}, false, ErrIdempotencyConflict
		}
		if existing, ok := m.builds[alias.buildID]; ok {
			return cloneBuild(existing), false, nil
		}
	}
	contentKey := prepared.ContentKey()
	for _, id := range m.order {
		existing := m.builds[id]
		if existing.ContentKey == contentKey {
			m.idem[idempotencyKey] = memoryIdempotency{buildID: existing.ID, requestHash: prepared.RequestHash}
			return cloneBuild(existing), false, nil
		}
	}
	for _, id := range m.order {
		existing := m.builds[id]
		if ActiveStatus(existing.Status) && existing.Recipe.Repository == prepared.Repository &&
			existing.Recipe.Name == prepared.Runtime {
			return Build{}, false, ErrActiveConflict
		}
	}
	build := NewBuildFromPrepared(prepared, idempotencyKey, now)
	m.builds[build.ID] = cloneBuild(build)
	m.order = append(m.order, build.ID)
	m.idem[idempotencyKey] = memoryIdempotency{buildID: build.ID, requestHash: prepared.RequestHash}
	return cloneBuild(build), true, nil
}

func (m *MemoryStore) GetBuild(_ context.Context, id string) (Build, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	build, ok := m.builds[id]
	if !ok {
		return Build{}, ErrNotFound
	}
	return cloneBuild(build), nil
}

func (m *MemoryStore) ListBuilds(_ context.Context, filter ListFilter) (BuildList, error) {
	filter, failure := NormalizeListFilter(filter)
	if failure != nil {
		return BuildList{}, failure
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	builds := make([]Build, 0, len(m.order))
	for _, id := range m.order {
		build := m.builds[id]
		if filter.Runtime != "" && build.Recipe.Name != filter.Runtime {
			continue
		}
		if filter.Status != "" && build.Status != filter.Status {
			continue
		}
		builds = append(builds, cloneBuild(build))
	}
	sort.Slice(builds, func(i, j int) bool {
		if !builds[i].CreatedAt.Equal(builds[j].CreatedAt) {
			return builds[i].CreatedAt.After(builds[j].CreatedAt)
		}
		return builds[i].ID > builds[j].ID
	})
	if filter.Cursor != "" {
		at, id, err := decodeCursor(filter.Cursor)
		if err != nil {
			return BuildList{}, err
		}
		kept := builds[:0]
		for _, build := range builds {
			if build.CreatedAt.Before(at) || (build.CreatedAt.Equal(at) && build.ID < id) {
				kept = append(kept, build)
			}
		}
		builds = kept
	}
	result := BuildList{Items: []Build{}}
	if len(builds) > filter.Limit {
		result.Items = builds[:filter.Limit]
		last := result.Items[len(result.Items)-1]
		result.NextCursor = encodeCursor(last.CreatedAt, last.ID)
	} else {
		result.Items = builds
	}
	return result, nil
}

func leaseActive(owner string, until *time.Time, now time.Time) bool {
	return owner != "" && until != nil && until.After(now)
}

func (m *MemoryStore) ClaimQueued(_ context.Context, owner string, now time.Time, lease time.Duration, concurrency int) (Build, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if concurrency <= 0 {
		concurrency = DefaultConcurrency
	}
	active := 0
	for _, build := range m.builds {
		if build.Status == StatusDispatching || build.Status == StatusBuilding || build.Status == StatusPinning {
			active++
		}
	}
	if active >= concurrency {
		return Build{}, false, nil
	}
	ids := append([]string(nil), m.order...)
	sort.Slice(ids, func(i, j int) bool {
		a, b := m.builds[ids[i]], m.builds[ids[j]]
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return a.ID < b.ID
	})
	for _, id := range ids {
		build := m.builds[id]
		if build.Status != StatusQueued || leaseActive(build.LeaseOwner, build.LeaseUntil, now) {
			continue
		}
		until := now.Add(lease)
		build.LeaseOwner = owner
		build.LeaseUntil = &until
		build.UpdatedAt = now
		m.builds[id] = build
		return cloneBuild(build), true, nil
	}
	return Build{}, false, nil
}

func (m *MemoryStore) ClaimPoll(_ context.Context, owner string, now time.Time, lease time.Duration) (Build, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := append([]string(nil), m.order...)
	sort.Slice(ids, func(i, j int) bool {
		a, b := m.builds[ids[i]], m.builds[ids[j]]
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return a.ID < b.ID
	})
	for _, id := range ids {
		build := m.builds[id]
		if build.Status != StatusDispatching && build.Status != StatusBuilding {
			continue
		}
		if leaseActive(build.LeaseOwner, build.LeaseUntil, now) {
			continue
		}
		if build.PollAfter != nil && build.PollAfter.After(now) {
			continue
		}
		until := now.Add(lease)
		build.LeaseOwner = owner
		build.LeaseUntil = &until
		build.UpdatedAt = now
		m.builds[id] = build
		return cloneBuild(build), true, nil
	}
	return Build{}, false, nil
}

func (m *MemoryStore) ClaimPinning(_ context.Context, owner string, now time.Time, lease time.Duration) (Build, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range m.order {
		build := m.builds[id]
		if build.Status != StatusPinning {
			continue
		}
		if leaseActive(build.LeaseOwner, build.LeaseUntil, now) {
			continue
		}
		until := now.Add(lease)
		build.LeaseOwner = owner
		build.LeaseUntil = &until
		build.UpdatedAt = now
		m.builds[id] = build
		return cloneBuild(build), true, nil
	}
	return Build{}, false, nil
}

func (m *MemoryStore) UpdateLeased(_ context.Context, id, owner string, now time.Time, lease time.Duration, fn func(*Build) error) (Build, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.builds[id]
	if !ok {
		return Build{}, ErrNotFound
	}
	if existing.LeaseOwner != owner || existing.LeaseOwner == "" || Terminal(existing.Status) {
		return Build{}, ErrLeaseLost
	}
	next := cloneBuild(existing)
	if err := fn(&next); err != nil {
		return Build{}, err
	}
	until := now.Add(lease)
	if next.LeaseOwner == "" {
		next.LeaseUntil = nil
	} else {
		next.LeaseOwner = owner
		next.LeaseUntil = &until
	}
	next.UpdatedAt = now
	next.SyncDerived()
	m.builds[id] = cloneBuild(next)
	return cloneBuild(next), nil
}

func (m *MemoryStore) CancelBuild(_ context.Context, id string, now time.Time) (Build, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.builds[id]
	if !ok {
		return Build{}, ErrNotFound
	}
	if Terminal(existing.Status) {
		return cloneBuild(existing), ErrNotCancelable
	}
	wasQueued := existing.Status == StatusQueued
	existing.Status = StatusCanceled
	existing.Stage = StageRunner
	existing.TerminalAt = timePtr(now.UTC())
	existing.CancelPending = !wasQueued && existing.WorkflowRunID != 0
	existing.LeaseOwner = ""
	existing.LeaseUntil = nil
	existing.UpdatedAt = now
	existing.AddStage(StageRunner, "canceled by request", now)
	if existing.Failure == nil {
		existing.Failure = &Failure{Stage: StageRunner, Reason: "canceled", Message: "canceled by request"}
	}
	existing.SyncDerived()
	m.builds[id] = cloneBuild(existing)
	return cloneBuild(existing), nil
}

func (m *MemoryStore) TakeCancelPending(_ context.Context, owner string, now time.Time, lease time.Duration) (Build, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range m.order {
		build := m.builds[id]
		if !build.CancelPending || leaseActive(build.LeaseOwner, build.LeaseUntil, now) {
			continue
		}
		until := now.Add(lease)
		build.LeaseOwner = owner
		build.LeaseUntil = &until
		build.UpdatedAt = now
		m.builds[id] = build
		return cloneBuild(build), true, nil
	}
	return Build{}, false, nil
}

func (m *MemoryStore) FinishCancel(_ context.Context, id, owner string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	build, ok := m.builds[id]
	if !ok || build.LeaseOwner != owner {
		return ErrLeaseLost
	}
	build.CancelPending = false
	build.LeaseOwner = ""
	build.LeaseUntil = nil
	build.UpdatedAt = now
	m.builds[id] = build
	return nil
}

func (m *MemoryStore) ClearCancelPending(_ context.Context, id string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	build, ok := m.builds[id]
	if !ok {
		return ErrNotFound
	}
	build.CancelPending = false
	build.UpdatedAt = now
	m.builds[id] = build
	return nil
}

func (m *MemoryStore) RetryPin(_ context.Context, id, owner string, now time.Time, lease time.Duration) (Build, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.builds[id]
	if !ok {
		return Build{}, false, ErrNotFound
	}
	if existing.Status == StatusSucceeded && (existing.Pin.State == PinOpen || existing.Pin.State == PinMerged) {
		return cloneBuild(existing), false, nil
	}
	if existing.Status == StatusPinning && !leaseActive(existing.LeaseOwner, existing.LeaseUntil, now) {
		// Recovery of an interrupted pin attempt.
	} else if existing.Status != StatusFailed || existing.Failure == nil || existing.Failure.Stage != StagePin || existing.Image.Digest == "" {
		return cloneBuild(existing), false, ErrPinNotRetryable
	}
	next := cloneBuild(existing)
	next.Status = StatusPinning
	next.Stage = StagePin
	next.Failure = nil
	next.Pin.State = PinPending
	next.PinError = ""
	next.TerminalAt = nil
	next.AddStage(StagePin, "pin retry", now)
	until := now.Add(lease)
	next.LeaseOwner = owner
	next.LeaseUntil = &until
	next.UpdatedAt = now
	next.SyncDerived()
	m.builds[id] = cloneBuild(next)
	return cloneBuild(next), true, nil
}

func (m *MemoryStore) MarkPinsSuperseded(_ context.Context, repository string, prNumbers []int, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(prNumbers) == 0 {
		return nil
	}
	wanted := make(map[int]bool, len(prNumbers))
	for _, number := range prNumbers {
		wanted[number] = true
	}
	for _, id := range m.order {
		build := m.builds[id]
		if build.Pin.Repository != repository || build.Pin.PRNumber == 0 || !wanted[build.Pin.PRNumber] {
			continue
		}
		if build.Pin.State != PinOpen && build.Pin.State != PinPending {
			continue
		}
		build.Pin.State = PinSuperseded
		build.UpdatedAt = now
		build.SyncDerived()
		m.builds[id] = cloneBuild(build)
	}
	return nil
}

func (m *MemoryStore) GetBaseState(_ context.Context) (BaseState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.base, nil
}

func (m *MemoryStore) ClaimBaseSweep(_ context.Context, owner string, now time.Time, lease time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sweepOwner != "" && m.sweepUntil.After(now) && m.sweepOwner != owner {
		return false, nil
	}
	m.sweepOwner = owner
	m.sweepUntil = now.Add(lease)
	return true, nil
}

func (m *MemoryStore) CompleteBaseSweep(_ context.Context, owner string, now time.Time, state BaseState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sweepOwner != owner {
		return ErrLeaseLost
	}
	if state.AppliedAt == nil {
		state.AppliedAt = timePtr(now.UTC())
	}
	m.base = state
	m.sweepOwner = ""
	m.sweepUntil = time.Time{}
	return nil
}

func (m *MemoryStore) ReleaseBaseSweep(_ context.Context, owner string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sweepOwner == owner {
		m.sweepOwner = ""
		m.sweepUntil = time.Time{}
	}
	return nil
}
