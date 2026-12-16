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
	return New(Deps{
		Store:          store,
		Projection:     store,
		Keys:           keys,
		Workflow:       starter,
		Factory:        &fakeFactory{snapshot: snapshot},
		Repositories:   map[string]string{"ws": "agentarchdev/agentarch"},
		KeyTTL:         time.Minute,
		StartupTimeout: time.Minute,
		RunMeta:        newFakeRunMeta(),
	})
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

func TestPostgresCodingGuardSerializesAcrossReplicas(t *testing.T) {
	t.Run("one active coding run wins and a terminal run frees the workspace", func(t *testing.T) {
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
		snapshot := codingSnapshot()
		svcA := newReplicaService(storeA, keys, starter, snapshot)
		svcB := newReplicaService(storeB, keys, starter, snapshot)

		type result struct {
			res Result
			err error
		}
		aCh := make(chan result, 1)
		bCh := make(chan result, 1)
		go func() {
			res, err := svcA.Create(ctx, Request{WorkspaceID: "ws", Agent: "coder"}, "idem-coding-a", "hash-coding-a")
			aCh <- result{res: res, err: err}
		}()
		select {
		case <-starter.startEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("first coding create never reached Workflow.Start")
		}
		go func() {
			res, err := svcB.Create(ctx, Request{WorkspaceID: "ws", Agent: "coder"}, "idem-coding-b", "hash-coding-b")
			bCh <- result{res: res, err: err}
		}()
		select {
		case early := <-bCh:
			t.Fatalf("second coding replica answered while the first was inside Workflow.Start: res=%+v err=%v", early.res, early.err)
		case <-time.After(150 * time.Millisecond):
		}
		close(starter.startRelease)

		first := <-aCh
		if first.err != nil {
			t.Fatalf("first coding create error = %v", first.err)
		}
		second := <-bCh
		var failure *Failure
		if !errors.As(second.err, &failure) || failure.Status != 429 || failure.Outcome != "coding_busy" {
			t.Fatalf("second coding create error = %v, want 429 coding_busy", second.err)
		}
		if generated, _ := keys.stats(); generated != 1 {
			t.Fatalf("keys generated = %d, want 1", generated)
		}
		if starts := starter.started(); len(starts) != 1 {
			t.Fatalf("workflow starts = %d, want only the first", len(starts))
		}
		all, err := storeA.All(ctx)
		if err != nil || len(all) != 1 {
			t.Fatalf("All() = %+v, %v, want one stored run", all, err)
		}

		// Once the active run is terminal, the other replica may create one.
		active, err := storeA.Get(ctx, first.res.Creation.Run.ID)
		if err != nil {
			t.Fatalf("Get(active) error: %v", err)
		}
		active.Status = runs.StatusSucceeded
		active.UpdatedAt = active.CreatedAt.Add(time.Second)
		if err := storeA.Update(ctx, active); err != nil {
			t.Fatalf("Update(active) error: %v", err)
		}
		allowed, err := svcB.Create(ctx, Request{WorkspaceID: "ws", Agent: "coder"}, "idem-coding-b", "hash-coding-b")
		if err != nil {
			t.Fatalf("coding create after terminal run error: %v", err)
		}
		if allowed.Outcome != "created" {
			t.Fatalf("coding create after terminal outcome = %q, want created", allowed.Outcome)
		}
		if starts := starter.started(); len(starts) != 2 {
			t.Fatalf("workflow starts after terminal = %d, want 2", len(starts))
		}
	})

	t.Run("a failed first coding create cleans up so the waiter can proceed", func(t *testing.T) {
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
		snapshot := codingSnapshot()
		svcA := newReplicaService(storeA, keys, starter, snapshot)
		svcB := newReplicaService(storeB, keys, starter, snapshot)

		type result struct {
			res Result
			err error
		}
		aCh := make(chan result, 1)
		bCh := make(chan result, 1)
		go func() {
			res, err := svcA.Create(ctx, Request{WorkspaceID: "ws", Agent: "coder"}, "idem-coding-fail-a", "hash-a")
			aCh <- result{res: res, err: err}
		}()
		select {
		case <-starter.startEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("first coding create never reached Workflow.Start")
		}
		go func() {
			res, err := svcB.Create(ctx, Request{WorkspaceID: "ws", Agent: "coder"}, "idem-coding-fail-b", "hash-b")
			bCh <- result{res: res, err: err}
		}()
		time.Sleep(150 * time.Millisecond)
		close(starter.startRelease)

		first := <-aCh
		var failure *Failure
		if !errors.As(first.err, &failure) || failure.Outcome != "start_failed" {
			t.Fatalf("first coding create error = %v, want start_failed", first.err)
		}
		second := <-bCh
		if second.err != nil {
			t.Fatalf("second coding create error = %v, want success after cleanup", second.err)
		}
		if second.res.Outcome != "created" {
			t.Fatalf("second coding create outcome = %q, want created", second.res.Outcome)
		}
		all, err := storeA.All(ctx)
		if err != nil || len(all) != 1 || all[0].ID != second.res.Creation.Run.ID {
			t.Fatalf("All() = %+v, %v, want only the successful run", all, err)
		}
		if generated, deleted := keys.stats(); generated != 2 || deleted != 1 {
			t.Fatalf("key stats generated=%d deleted=%d, want 2/1", generated, deleted)
		}
	})
}
