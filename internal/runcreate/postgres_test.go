package runcreate

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/litellm"
	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/runs"
)

func openRuncreateStorePool(t *testing.T, schema string) *pgxpool.Pool {
	t.Helper()
	base := pgtest.URL(t)
	cfg, err := pgxpool.ParseConfig(base)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	cfg.MaxConns = 4
	quoted := pgx.Identifier{schema}.Sanitize()
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `SET search_path TO `+quoted)
		return err
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open independent pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// replicaKeys is a thread-safe litellm.Client shared by replica services.
type replicaKeys struct {
	mu        sync.Mutex
	generated int
	deleted   int
	keys      []string
}

func (k *replicaKeys) Generate(_ context.Context, req litellm.GenerateRequest) (litellm.Generated, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.generated++
	key := fmt.Sprintf("sk-replica-%d", k.generated)
	k.keys = append(k.keys, key)
	return litellm.Generated{Key: key, Alias: req.Alias}, nil
}

func (k *replicaKeys) Info(context.Context, string) (litellm.KeyInfo, error) {
	return litellm.KeyInfo{}, nil
}

func (k *replicaKeys) Spend(context.Context, litellm.SpendRequest) (litellm.SpendRecord, error) {
	return litellm.SpendRecord{}, nil
}

func (k *replicaKeys) Delete(context.Context, string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.deleted++
	return nil
}

func (k *replicaKeys) stats() (generated, deleted int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.generated, k.deleted
}

// replicaStarter is a thread-safe Workflow fake that can hold the first Start
// and return configured errors in order.
type replicaStarter struct {
	mu           sync.Mutex
	calls        int
	starts       []runs.StartRequest
	errs         []error
	startEntered chan struct{}
	startRelease chan struct{}
	startOnce    sync.Once
}

func (s *replicaStarter) Start(_ context.Context, req runs.StartRequest) error {
	s.startOnce.Do(func() {
		if s.startEntered != nil {
			close(s.startEntered)
		}
		if s.startRelease != nil {
			<-s.startRelease
		}
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if len(s.errs) > 0 {
		err := s.errs[0]
		s.errs = s.errs[1:]
		if err != nil {
			return err
		}
	}
	s.starts = append(s.starts, req)
	return nil
}

func (s *replicaStarter) Cancel(context.Context, string) error { return nil }

func (s *replicaStarter) Approve(context.Context, string, runs.ApprovalDecision, string) error {
	return nil
}

func (s *replicaStarter) started() []runs.StartRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]runs.StartRequest(nil), s.starts...)
}

func (s *replicaStarter) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func newReplicaService(store runs.Store, keys litellm.Client, starter runs.Workflow, snapshot factory.Snapshot) *Service {
	return newReplicaServiceWith(store, keys, starter, snapshot, store, newFakeRunMeta())
}

func newReplicaServiceWith(
	store runs.Store,
	keys litellm.Client,
	starter runs.Workflow,
	snapshot factory.Snapshot,
	projection runs.Projection,
	meta runmeta.Recorder,
) *Service {
	return New(Deps{
		Store:          store,
		Projection:     projection,
		Keys:           keys,
		Workflow:       starter,
		Factory:        &fakeFactory{snapshot: snapshot},
		Repositories:   map[string][]string{"ws": {"agentarchdev/agentarch"}},
		KeyTTL:         time.Minute,
		StartupTimeout: time.Minute,
		RunMeta:        meta,
	})
}

// notFoundProjection is the Temporal answer for a workflow that does not
// exist yet (a stored run whose Start has not run or was accepted).
type notFoundProjection struct{}

func (notFoundProjection) Get(context.Context, string) (runs.Run, error) {
	return runs.Run{}, runs.ErrNotFound
}

// pausedReplicaKeys blocks the first Generate call and records which keys were
// deleted, so a stale owner's mint and cleanup are deterministic.
type pausedReplicaKeys struct {
	mu           sync.Mutex
	calls        int
	generated    int
	deleted      []string
	firstEntered chan struct{}
	firstRelease chan struct{}
}

func (k *pausedReplicaKeys) Generate(_ context.Context, req litellm.GenerateRequest) (litellm.Generated, error) {
	k.mu.Lock()
	k.calls++
	call := k.calls
	k.mu.Unlock()
	if call == 1 {
		close(k.firstEntered)
		<-k.firstRelease
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.generated++
	key := fmt.Sprintf("sk-paused-%d", k.generated)
	return litellm.Generated{Key: key, Alias: req.Alias}, nil
}

func (k *pausedReplicaKeys) Info(context.Context, string) (litellm.KeyInfo, error) {
	return litellm.KeyInfo{}, nil
}

func (k *pausedReplicaKeys) Spend(context.Context, litellm.SpendRequest) (litellm.SpendRecord, error) {
	return litellm.SpendRecord{}, nil
}

func (k *pausedReplicaKeys) Delete(_ context.Context, key string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.deleted = append(k.deleted, key)
	return nil
}

func (k *pausedReplicaKeys) stats() (generated int, deleted []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.generated, append([]string(nil), k.deleted...)
}

// pausedRunMeta blocks the first Record call, after the run and key are stored
// and before Workflow.Start.
type pausedRunMeta struct {
	inner   *fakeRunMeta
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	release chan struct{}
}

func (m *pausedRunMeta) Record(ctx context.Context, record runmeta.Record) (bool, error) {
	m.mu.Lock()
	m.calls++
	call := m.calls
	m.mu.Unlock()
	if call == 1 {
		close(m.entered)
		<-m.release
	}
	return m.inner.Record(ctx, record)
}

func (m *pausedRunMeta) Get(ctx context.Context, runID string) (runmeta.Record, error) {
	return m.inner.Get(ctx, runID)
}

func (m *pausedRunMeta) Delete(ctx context.Context, runID string) error {
	return m.inner.Delete(ctx, runID)
}

func TestPostgresIdempotencySerializesWholeCreateAcrossReplicas(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()

	storeA := runs.NewPostgresStore(openRuncreateStorePool(t, db.Schema))
	storeB := runs.NewPostgresStore(openRuncreateStorePool(t, db.Schema))
	keys := &replicaKeys{}
	starter := &replicaStarter{
		startEntered: make(chan struct{}),
		startRelease: make(chan struct{}),
		errs:         []error{errors.New("temporal unavailable")},
	}
	snapshot := testSnapshot(factory.KindShell)
	svcA := newReplicaService(storeA, keys, starter, snapshot)
	svcB := newReplicaService(storeB, keys, starter, snapshot)

	type result struct {
		res Result
		err error
	}
	aCh := make(chan result, 1)
	bCh := make(chan result, 1)
	req := Request{WorkspaceID: "ws", Agent: "coder"}
	go func() {
		res, err := svcA.Create(ctx, req, "idem-cross-fail", "hash-cross-fail")
		aCh <- result{res: res, err: err}
	}()
	select {
	case <-starter.startEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("first replica never reached Workflow.Start")
	}

	go func() {
		res, err := svcB.Create(ctx, req, "idem-cross-fail", "hash-cross-fail")
		bCh <- result{res: res, err: err}
	}()
	select {
	case early := <-bCh:
		t.Fatalf("second replica answered while the first was inside Workflow.Start: res=%+v err=%v", early.res, early.err)
	case <-time.After(150 * time.Millisecond):
	}
	close(starter.startRelease)

	first := <-aCh
	if first.err == nil {
		t.Fatalf("first create error = nil, want start_failed")
	}
	var failure *Failure
	if !errors.As(first.err, &failure) || failure.Outcome != "start_failed" || !failure.Recorded || failure.Kept {
		t.Fatalf("first create failure = %+v, want recorded start_failed fully cleaned up", failure)
	}
	second := <-bCh
	if second.err != nil {
		t.Fatalf("second create error = %v, want a fresh successful create", second.err)
	}
	if second.res.Outcome != "created" {
		t.Fatalf("second create outcome = %q, want created", second.res.Outcome)
	}
	if second.res.Creation.Run.ID == failure.RunID {
		t.Fatalf("second create reused failed run id %q", failure.RunID)
	}
	generated, deleted := keys.stats()
	if generated != 2 || deleted != 1 {
		t.Fatalf("key stats generated=%d deleted=%d, want 2/1", generated, deleted)
	}
	if calls := starter.callCount(); calls != 2 {
		t.Fatalf("workflow Start calls = %d, want 2 (failed first, successful retry)", calls)
	}
	if started := starter.started(); len(started) != 1 || started[0].Run.ID != second.res.Creation.Run.ID {
		t.Fatalf("started = %+v, want only the retry's run", started)
	}
	if _, err := storeB.Get(ctx, failure.RunID); !errors.Is(err, runs.ErrNotFound) {
		t.Fatalf("Get(failed run) error = %v, want ErrNotFound after durable cleanup", err)
	}
	all, err := storeB.All(ctx)
	if err != nil || len(all) != 1 || all[0].ID != second.res.Creation.Run.ID {
		t.Fatalf("All() = %+v, %v, want only the retry run", all, err)
	}
	replayed, found, err := storeB.Replay(ctx, "idem-cross-fail", "hash-cross-fail")
	if err != nil || !found || replayed.Run.ID != second.res.Creation.Run.ID || replayed.Key != second.res.Creation.Key {
		t.Fatalf("Replay() = %+v found=%v err=%v, want the retry run", replayed, found, err)
	}
}

func TestPostgresConcurrentIdenticalCreateAcrossReplicasReplaysSameRun(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()

	storeA := runs.NewPostgresStore(openRuncreateStorePool(t, db.Schema))
	storeB := runs.NewPostgresStore(openRuncreateStorePool(t, db.Schema))
	keys := &replicaKeys{}
	starter := &replicaStarter{
		startEntered: make(chan struct{}),
		startRelease: make(chan struct{}),
	}
	snapshot := testSnapshot(factory.KindShell)
	svcA := newReplicaService(storeA, keys, starter, snapshot)
	svcB := newReplicaService(storeB, keys, starter, snapshot)

	type result struct {
		res Result
		err error
	}
	aCh := make(chan result, 1)
	bCh := make(chan result, 1)
	req := Request{WorkspaceID: "ws", Agent: "coder"}
	go func() {
		res, err := svcA.Create(ctx, req, "idem-cross-replay", "hash-cross-replay")
		aCh <- result{res: res, err: err}
	}()
	select {
	case <-starter.startEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("first replica never reached Workflow.Start")
	}
	go func() {
		res, err := svcB.Create(ctx, req, "idem-cross-replay", "hash-cross-replay")
		bCh <- result{res: res, err: err}
	}()
	select {
	case early := <-bCh:
		t.Fatalf("second replica answered while the first was inside Workflow.Start: res=%+v err=%v", early.res, early.err)
	case <-time.After(150 * time.Millisecond):
	}
	close(starter.startRelease)

	first := <-aCh
	if first.err != nil {
		t.Fatalf("first create error = %v", first.err)
	}
	second := <-bCh
	if second.err != nil {
		t.Fatalf("second create error = %v", second.err)
	}
	if first.res.Outcome != "created" || second.res.Outcome != "replayed" {
		t.Fatalf("outcomes = %q, %q, want created and replayed", first.res.Outcome, second.res.Outcome)
	}
	if second.res.Creation.Run.ID != first.res.Creation.Run.ID ||
		second.res.Creation.Key != first.res.Creation.Key ||
		!second.res.Creation.Replayed {
		t.Fatalf("replay creation = %+v, want first creation %+v", second.res.Creation, first.res.Creation)
	}
	generated, deleted := keys.stats()
	if generated != 1 || deleted != 0 {
		t.Fatalf("key stats generated=%d deleted=%d, want 1/0", generated, deleted)
	}
	if calls := starter.callCount(); calls != 1 {
		t.Fatalf("workflow Start calls = %d, want 1", calls)
	}
	all, err := storeA.All(ctx)
	if err != nil || len(all) != 1 || all[0].ID != first.res.Creation.Run.ID {
		t.Fatalf("All() = %+v, %v, want one run", all, err)
	}

	// The same key with a different request body is a 409 conflict on the
	// other replica as well, with no mint or workflow start.
	_, err = svcB.Create(ctx, req, "idem-cross-replay", "a-different-request-hash")
	var failure *Failure
	if !errors.As(err, &failure) || failure.Status != 409 || failure.Outcome != "conflict" || !failure.Refused {
		t.Fatalf("conflicting create error = %v, want 409 conflict", err)
	}
	if generated, deleted := keys.stats(); generated != 1 || deleted != 0 {
		t.Fatalf("key stats after conflict generated=%d deleted=%d, want 1/0", generated, deleted)
	}
	if calls := starter.callCount(); calls != 1 {
		t.Fatalf("workflow Start calls after conflict = %d, want 1", calls)
	}
}

func TestPostgresServiceReclaimsExpiredPendingReservationForDifferentBody(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()

	store := runs.NewPostgresStore(openRuncreateStorePool(t, db.Schema))
	keys := &replicaKeys{}
	starter := &replicaStarter{}
	svc := newReplicaService(store, keys, starter, testSnapshot(factory.KindShell))
	req := Request{WorkspaceID: "ws", Agent: "coder"}

	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO run_idempotency
			(idempotency_key, request_hash, run_id, state, owner_token, lease_expires_at)
		VALUES ($1, $2, $3, 'pending', 'dead-owner', now() - interval '1 hour')`,
		"idem-expired-service", "hash-old", "crashed-old",
	); err != nil {
		t.Fatalf("seed expired pending reservation: %v", err)
	}
	created, err := svc.Create(ctx, req, "idem-expired-service", "hash-new")
	if err != nil {
		t.Fatalf("Create() over expired pending reservation error: %v", err)
	}
	if created.Outcome != "created" || created.Creation.Replayed {
		t.Fatalf("Create() outcome = %q replayed=%v, want created", created.Outcome, created.Creation.Replayed)
	}
	if generated, deleted := keys.stats(); generated != 1 || deleted != 0 {
		t.Fatalf("key stats generated=%d deleted=%d, want 1/0", generated, deleted)
	}
	if starts := starter.started(); len(starts) != 1 || starts[0].Run.ID != created.Creation.Run.ID {
		t.Fatalf("workflow starts = %+v, want the new run", starts)
	}
	if _, err := store.Get(ctx, "crashed-old"); !errors.Is(err, runs.ErrNotFound) {
		t.Fatalf("Get(crashed-old) error = %v, want ErrNotFound", err)
	}
	if _, _, err := store.Replay(ctx, "idem-expired-service", "hash-old"); !errors.Is(err, runs.ErrIdempotencyConflict) {
		t.Fatalf("Replay(old body) after completion error = %v, want ErrIdempotencyConflict", err)
	}

	// A live pending reservation still rejects a different body with 409.
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO run_idempotency
			(idempotency_key, request_hash, run_id, state, owner_token, lease_expires_at)
		VALUES ($1, $2, $3, 'pending', 'live-owner', now() + interval '1 hour')`,
		"idem-live-service", "hash-old", "live-run",
	); err != nil {
		t.Fatalf("seed live pending reservation: %v", err)
	}
	_, err = svc.Create(ctx, req, "idem-live-service", "hash-new")
	var failure *Failure
	if !errors.As(err, &failure) || failure.Status != 409 || failure.Outcome != "conflict" || !failure.Refused {
		t.Fatalf("live pending different body error = %v, want 409 conflict", err)
	}
	if generated, deleted := keys.stats(); generated != 1 || deleted != 0 {
		t.Fatalf("key stats after live conflict generated=%d deleted=%d, want 1/0", generated, deleted)
	}
	if starts := starter.started(); len(starts) != 1 {
		t.Fatalf("workflow starts after live conflict = %d, want 1", len(starts))
	}
	var state, owner string
	if err := db.Pool.QueryRow(ctx, `
		SELECT state, owner_token FROM run_idempotency WHERE idempotency_key = 'idem-live-service'`,
	).Scan(&state, &owner); err != nil || state != "pending" || owner != "live-owner" {
		t.Fatalf("live pending row = state %q owner %q err %v, want untouched", state, owner, err)
	}
}
