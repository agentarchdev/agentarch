package runs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/agentarchdev/agentarch/internal/postgres/pgtest"
)

func openStorePool(t *testing.T, schema string) *pgxpool.Pool {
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

func TestPostgresStorePersistsAcrossIndependentPools(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()

	store1 := NewPostgresStore(openStorePool(t, db.Schema))
	run := contractRun("run-restart-1", "ws-restart")
	created, err := store1.Create(ctx, run, "idem-restart", "hash-restart",
		func(context.Context) (string, error) { return "sk-restart-secret", nil })
	if err != nil {
		t.Fatalf("Create() unexpected error: %v", err)
	}

	// A fresh pool and store stand in for a restarted control-plane process.
	store2 := NewPostgresStore(openStorePool(t, db.Schema))
	got, err := store2.Get(ctx, run.ID)
	if err != nil {
		t.Fatalf("Get() after restart error: %v", err)
	}
	assertRunEqual(t, got, run)
	if key, err := store2.Key(ctx, run.ID); err != nil || key != created.Key {
		t.Fatalf("Key() after restart = %q, %v, want %q", key, err, created.Key)
	}
	replayed, found, err := store2.Replay(ctx, "idem-restart", "hash-restart")
	if err != nil || !found || replayed.Key != created.Key || replayed.Run.ID != run.ID {
		t.Fatalf("Replay() after restart = %+v found=%v err=%v", replayed, found, err)
	}
	coding, err := store2.CodingRuns(ctx, "ws-restart")
	if err != nil || len(coding) != 1 || coding[0].ID != run.ID {
		t.Fatalf("CodingRuns() after restart = %+v, %v", coding, err)
	}
	all, err := store2.All(ctx)
	if err != nil || len(all) != 1 {
		t.Fatalf("All() after restart = %+v, %v", all, err)
	}

	updated := got
	updated.Status = StatusSucceeded
	updated.UpdatedAt = updated.CreatedAt.Add(time.Minute)
	updated.Verification = &VerificationResult{Result: "passed"}
	if err := store2.Update(ctx, updated); err != nil {
		t.Fatalf("Update() unexpected error: %v", err)
	}
	store3 := NewPostgresStore(openStorePool(t, db.Schema))
	afterUpdate, err := store3.Get(ctx, run.ID)
	if err != nil {
		t.Fatalf("Get() after update and restart error: %v", err)
	}
	assertRunEqual(t, afterUpdate, updated)
	if key, err := store3.Key(ctx, run.ID); err != nil || key != created.Key {
		t.Fatalf("Key() after update = %q, %v, want %q", key, err, created.Key)
	}
}

func TestPostgresStoreConcurrentCreatesAcrossIndependentStores(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()

	const callers = 4
	stores := make([]*PostgresStore, callers)
	for i := range stores {
		stores[i] = NewPostgresStore(openStorePool(t, db.Schema))
	}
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
			results[i], errs[i] = stores[i].Create(
				ctx,
				contractRun(fmt.Sprintf("run-replica-%d", i), "ws-replica"),
				"idem-replica",
				"hash-replica",
				func(context.Context) (string, error) {
					n := mintCalls.Add(1)
					time.Sleep(40 * time.Millisecond)
					return fmt.Sprintf("sk-replica-%d", n), nil
				},
			)
		}(i)
	}
	close(start)
	wg.Wait()

	if mintCalls.Load() != 1 {
		t.Fatalf("mint calls = %d, want 1 across replicas", mintCalls.Load())
	}
	runID, key := results[0].Run.ID, results[0].Key
	replayed := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("replica %d error = %v", i, errs[i])
		}
		if results[i].Run.ID != runID || results[i].Key != key || !results[i].Stored {
			t.Fatalf("replica %d creation = %+v, want run %q key %q", i, results[i], runID, key)
		}
		if results[i].Replayed {
			replayed++
		}
	}
	if replayed != callers-1 {
		t.Fatalf("replayed creations = %d, want %d", replayed, callers-1)
	}

	var runs, keys, idem int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM runs`).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM run_keys`).Scan(&keys); err != nil {
		t.Fatal(err)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM run_idempotency WHERE state = 'complete'`).Scan(&idem); err != nil {
		t.Fatal(err)
	}
	if runs != 1 || keys != 1 || idem != 1 {
		t.Fatalf("stored rows runs=%d keys=%d complete-idempotency=%d, want 1/1/1", runs, keys, idem)
	}

	// The same key with a different body is a conflict on any replica and
	// mints nothing.
	if _, err := stores[2].Create(ctx, contractRun("run-conflict", "ws-replica"), "idem-replica", "hash-other",
		func(context.Context) (string, error) {
			t.Fatal("mint called for a conflicting request")
			return "", nil
		}); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("conflicting Create() error = %v, want ErrIdempotencyConflict", err)
	}
	if mintCalls.Load() != 1 {
		t.Fatalf("mint calls after conflict = %d, want 1", mintCalls.Load())
	}
}

func TestPostgresStorePendingReservationWaitAndRecovery(t *testing.T) {
	t.Run("waits for an unexpired reservation then takes over", func(t *testing.T) {
		db := pgtest.New(t)
		db.Migrate(t)
		ctx := context.Background()
		store := NewPostgresStoreWithOptions(db.Pool, PostgresStoreOptions{
			ReservationLeaseTTL:     2 * time.Second,
			ReservationPollInterval: 10 * time.Millisecond,
		})
		if _, err := db.Pool.Exec(ctx, `
			INSERT INTO run_idempotency
				(idempotency_key, request_hash, run_id, state, owner_token, lease_expires_at)
			VALUES ($1, $2, $3, 'pending', 'dead-owner', now() + interval '2 seconds')`,
			"idem-pending", "hash-pending", "crashed-run",
		); err != nil {
			t.Fatalf("seed pending reservation: %v", err)
		}

		// Pending is not an outcome yet. A live reservation still rejects a
		// different request hash.
		if _, found, err := store.Replay(ctx, "idem-pending", "hash-pending"); err != nil || found {
			t.Fatalf("Replay(pending) = found:%v err:%v, want no outcome", found, err)
		}
		if _, _, err := store.Replay(ctx, "idem-pending", "other-hash"); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("Replay(pending, other hash) error = %v, want ErrIdempotencyConflict", err)
		}
		if _, err := store.Create(ctx, contractRun("run-pending-conflict", "ws"), "idem-pending", "other-hash",
			func(context.Context) (string, error) {
				t.Fatal("mint called for a conflicting pending reservation")
				return "", nil
			}); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("Create(pending, other hash) error = %v, want ErrIdempotencyConflict", err)
		}

		// Shorten the lease so the waiter observes the unexpired hold and then
		// takes over deterministically.
		if _, err := db.Pool.Exec(ctx, `
			UPDATE run_idempotency
			SET lease_expires_at = now() + interval '250 milliseconds'
			WHERE idempotency_key = 'idem-pending'`,
		); err != nil {
			t.Fatalf("shorten pending lease: %v", err)
		}

		type result struct {
			creation Creation
			err      error
		}
		resCh := make(chan result, 1)
		mintCalls := atomic.Int32{}
		go func() {
			creation, err := store.Create(ctx, contractRun("run-pending-winner", "ws"), "idem-pending", "hash-pending",
				func(context.Context) (string, error) {
					mintCalls.Add(1)
					return "sk-pending-winner", nil
				})
			resCh <- result{creation: creation, err: err}
		}()

		time.Sleep(60 * time.Millisecond)
		select {
		case res := <-resCh:
			t.Fatalf("Create() finished while the pending lease was unexpired: %+v err=%v", res.creation, res.err)
		default:
		}
		var runID, state string
		if err := db.Pool.QueryRow(ctx,
			`SELECT run_id, state FROM run_idempotency WHERE idempotency_key = $1`, "idem-pending",
		).Scan(&runID, &state); err != nil {
			t.Fatalf("read reservation while waiting: %v", err)
		}
		if runID != "crashed-run" || state != "pending" {
			t.Fatalf("reservation while waiting = run %q state %q, want the old pending owner", runID, state)
		}

		select {
		case res := <-resCh:
			if res.err != nil {
				t.Fatalf("Create() after pending lease expired error: %v", res.err)
			}
			if res.creation.Replayed || res.creation.Key != "sk-pending-winner" || res.creation.Run.ID != "run-pending-winner" {
				t.Fatalf("Create() after pending lease = %+v, want a fresh run", res.creation)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Create() did not recover the expired pending reservation")
		}
		if mintCalls.Load() != 1 {
			t.Fatalf("mint calls = %d, want 1", mintCalls.Load())
		}
		if _, err := store.Get(ctx, "crashed-run"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get(crashed-run) error = %v, want ErrNotFound", err)
		}
	})

	t.Run("recovers an already expired reservation immediately", func(t *testing.T) {
		db := pgtest.New(t)
		db.Migrate(t)
		ctx := context.Background()
		store := NewPostgresStore(db.Pool)
		if _, err := db.Pool.Exec(ctx, `
			INSERT INTO run_idempotency
				(idempotency_key, request_hash, run_id, state, owner_token, lease_expires_at)
			VALUES ($1, $2, $3, 'pending', 'dead-owner', now() - interval '1 second')`,
			"idem-expired", "hash-expired", "crashed-expired",
		); err != nil {
			t.Fatalf("seed pending reservation: %v", err)
		}
		created, err := store.Create(ctx, contractRun("run-expired-new", "ws"), "idem-expired", "hash-expired",
			func(context.Context) (string, error) { return "sk-expired-new", nil })
		if err != nil {
			t.Fatalf("Create() unexpected error: %v", err)
		}
		if created.Replayed || created.Run.ID != "run-expired-new" || created.Key != "sk-expired-new" {
			t.Fatalf("Create() = %+v, want fresh run", created)
		}
	})

	t.Run("reclaims an expired pending reservation with a different request hash", func(t *testing.T) {
		db := pgtest.New(t)
		db.Migrate(t)
		ctx := context.Background()
		store := NewPostgresStore(db.Pool)

		// Replay removes an expired abandoned reservation regardless of hash,
		// so a follow-up Create with a new body can proceed.
		if _, err := db.Pool.Exec(ctx, `
			INSERT INTO run_idempotency
				(idempotency_key, request_hash, run_id, state, owner_token, lease_expires_at)
			VALUES ($1, $2, $3, 'pending', 'dead-owner', now() - interval '1 hour')`,
			"idem-expired-replay", "hash-old", "crashed-old",
		); err != nil {
			t.Fatalf("seed expired pending reservation: %v", err)
		}
		if _, found, err := store.Replay(ctx, "idem-expired-replay", "hash-new"); err != nil || found {
			t.Fatalf("Replay(expired pending, different hash) = found:%v err:%v, want no outcome", found, err)
		}
		var count int
		if err := db.Pool.QueryRow(ctx,
			`SELECT count(*) FROM run_idempotency WHERE idempotency_key = $1`, "idem-expired-replay",
		).Scan(&count); err != nil || count != 0 {
			t.Fatalf("expired pending row after Replay = %d, %v, want removed", count, err)
		}
		created, err := store.Create(ctx, contractRun("run-expired-replay-new", "ws"), "idem-expired-replay", "hash-new",
			func(context.Context) (string, error) { return "sk-expired-replay-new", nil })
		if err != nil {
			t.Fatalf("Create() after Replay cleanup error: %v", err)
		}
		if created.Replayed || created.Run.ID != "run-expired-replay-new" || created.Key != "sk-expired-replay-new" {
			t.Fatalf("Create() after Replay cleanup = %+v, want fresh run", created)
		}

		// Create itself takes over an expired pending reservation for a
		// different hash and replaces its stored request hash.
		if _, err := db.Pool.Exec(ctx, `
			INSERT INTO run_idempotency
				(idempotency_key, request_hash, run_id, state, owner_token, lease_expires_at)
			VALUES ($1, $2, $3, 'pending', 'dead-owner', now() - interval '1 hour')`,
			"idem-expired-create", "hash-old", "crashed-old",
		); err != nil {
			t.Fatalf("seed expired pending reservation: %v", err)
		}
		created, err = store.Create(ctx, contractRun("run-expired-create-new", "ws"), "idem-expired-create", "hash-new",
			func(context.Context) (string, error) { return "sk-expired-create-new", nil })
		if err != nil {
			t.Fatalf("Create(expired pending, different hash) error: %v", err)
		}
		if created.Replayed || created.Run.ID != "run-expired-create-new" || created.Key != "sk-expired-create-new" {
			t.Fatalf("Create(expired pending, different hash) = %+v, want fresh run", created)
		}
		var hash, runID, state string
		if err := db.Pool.QueryRow(ctx, `
			SELECT request_hash, run_id, state FROM run_idempotency WHERE idempotency_key = $1`,
			"idem-expired-create",
		).Scan(&hash, &runID, &state); err != nil {
			t.Fatalf("read reclaimed idempotency row: %v", err)
		}
		if hash != "hash-new" || runID != "run-expired-create-new" || state != "complete" {
			t.Fatalf("reclaimed idempotency row = hash=%q run=%q state=%q, want new complete outcome", hash, runID, state)
		}
		if _, found, err := store.Replay(ctx, "idem-expired-create", "hash-new"); err != nil || !found {
			t.Fatalf("Replay(new hash) after reclaim = found:%v err:%v, want outcome", found, err)
		}
		if _, _, err := store.Replay(ctx, "idem-expired-create", "hash-old"); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("Replay(old hash) after reclaim error = %v, want ErrIdempotencyConflict", err)
		}
		if _, err := store.Get(ctx, "crashed-old"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get(crashed-old) error = %v, want ErrNotFound", err)
		}
	})
}

func TestPostgresStoreMintAndPersistenceFailuresReleaseReservation(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()
	store := NewPostgresStoreWithOptions(db.Pool, PostgresStoreOptions{
		ReservationLeaseTTL:     time.Minute,
		ReservationPollInterval: 10 * time.Millisecond,
	})
	countRows := func() (runs, keys, idem int) {
		t.Helper()
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM runs`).Scan(&runs); err != nil {
			t.Fatal(err)
		}
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM run_keys`).Scan(&keys); err != nil {
			t.Fatal(err)
		}
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM run_idempotency`).Scan(&idem); err != nil {
			t.Fatal(err)
		}
		return runs, keys, idem
	}

	run := contractRun("run-mint-fail", "ws")
	created, err := store.Create(ctx, run, "idem-mint-fail", "hash-mint-fail",
		func(context.Context) (string, error) {
			return "", errors.New("proxy unavailable")
		})
	if err == nil {
		t.Fatal("Create() error = nil, want the mint failure")
	}
	if created.Stored {
		t.Fatal("Create() Stored = true after a failed mint")
	}
	if _, found, err := store.Replay(ctx, "idem-mint-fail", "hash-mint-fail"); err != nil || found {
		t.Fatalf("Replay() after failed mint = found:%v err:%v, want none", found, err)
	}
	if runs, keys, idem := countRows(); runs != 0 || keys != 0 || idem != 0 {
		t.Fatalf("rows after failed mint = runs:%d keys:%d idempotency:%d, want 0/0/0", runs, keys, idem)
	}

	// An empty minted key is an error too, and the empty attempt leaves no
	// reservation or key material behind.
	if _, err := store.Create(ctx, contractRun("run-empty-key", "ws"), "idem-mint-fail", "hash-mint-fail",
		func(context.Context) (string, error) {
			return "", nil
		}); err == nil {
		t.Fatal("Create() empty-key error = nil, want an error")
	}
	if runs, keys, idem := countRows(); runs != 0 || keys != 0 || idem != 0 {
		t.Fatalf("rows after empty key = runs:%d keys:%d idempotency:%d, want 0/0/0", runs, keys, idem)
	}

	// The reservation was released, so a retry mints immediately.
	retried, err := store.Create(ctx, contractRun("run-mint-retry", "ws"), "idem-mint-fail", "hash-mint-fail",
		func(context.Context) (string, error) { return "sk-mint-retry", nil })
	if err != nil {
		t.Fatalf("Create() retry error: %v", err)
	}
	if retried.Replayed || retried.Key != "sk-mint-retry" {
		t.Fatalf("Create() retry = %+v", retried)
	}

	// A persistence failure after a successful mint leaves the existing run
	// untouched, releases the reservation, and never leaks the minted key in
	// the error.
	existing := contractRun("run-dup", "ws")
	if _, err := store.Create(ctx, existing, "idem-existing", "hash-existing",
		func(context.Context) (string, error) { return "sk-existing", nil }); err != nil {
		t.Fatalf("seed existing run: %v", err)
	}
	_, err = store.Create(ctx, contractRun("run-dup", "ws"), "idem-dup-fail", "hash-dup-fail",
		func(context.Context) (string, error) { return "sk-dup-secret", nil })
	if err == nil {
		t.Fatal("Create() duplicate run id error = nil, want an error")
	}
	if strings.Contains(err.Error(), "sk-dup-secret") {
		t.Fatalf("Create() error leaked the minted key: %v", err)
	}
	if _, found, replayErr := store.Replay(ctx, "idem-dup-fail", "hash-dup-fail"); replayErr != nil || found {
		t.Fatalf("Replay() after persistence failure = found:%v err:%v, want none", found, replayErr)
	}
	got, err := store.Get(ctx, existing.ID)
	if err != nil {
		t.Fatalf("Get(existing) after persistence failure error: %v", err)
	}
	assertRunEqual(t, got, existing)
	if key, err := store.Key(ctx, existing.ID); err != nil || key != "sk-existing" {
		t.Fatalf("Key(existing) after persistence failure = %q, %v", key, err)
	}
	retry, err := store.Create(ctx, contractRun("run-dup-retry", "ws"), "idem-dup-fail", "hash-dup-fail",
		func(context.Context) (string, error) { return "sk-dup-retry", nil })
	if err != nil {
		t.Fatalf("Create() after persistence failure retry error: %v", err)
	}
	if retry.Replayed || retry.Key != "sk-dup-retry" {
		t.Fatalf("Create() after persistence failure retry = %+v", retry)
	}
}

func TestPostgresStoreLostReservationDoesNotDuplicateRun(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()

	storeA := NewPostgresStoreWithOptions(db.Pool, PostgresStoreOptions{
		ReservationLeaseTTL:      10 * time.Second,
		ReservationRenewInterval: 5 * time.Second,
		ReservationPollInterval:  10 * time.Millisecond,
	})
	storeB := NewPostgresStoreWithOptions(db.Pool, PostgresStoreOptions{
		ReservationPollInterval: 10 * time.Millisecond,
	})
	mintEntered := make(chan struct{})
	releaseMint := make(chan struct{})
	type result struct {
		creation Creation
		err      error
	}
	aCh := make(chan result, 1)
	go func() {
		creation, err := storeA.Create(ctx, contractRun("run-crash-a", "ws"), "idem-crash-mid", "hash-crash-mid",
			func(context.Context) (string, error) {
				close(mintEntered)
				<-releaseMint
				return "sk-crash-a-secret", nil
			})
		aCh <- result{creation: creation, err: err}
	}()
	select {
	case <-mintEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("store A never reached mint")
	}

	// The owner crashed or lost its lease after minting; another store may
	// recover the pending reservation.
	if _, err := db.Pool.Exec(ctx, `
		UPDATE run_idempotency
		SET owner_token = 'crashed-other-owner',
		    lease_expires_at = now() - interval '1 second'
		WHERE idempotency_key = $1 AND state = 'pending'`,
		"idem-crash-mid",
	); err != nil {
		t.Fatalf("simulate lost reservation: %v", err)
	}
	runB := contractRun("run-crash-b", "ws")
	createdB, err := storeB.Create(ctx, runB, "idem-crash-mid", "hash-crash-mid",
		func(context.Context) (string, error) { return "sk-crash-b", nil })
	if err != nil {
		t.Fatalf("store B recovery error: %v", err)
	}
	if createdB.Replayed || createdB.Key != "sk-crash-b" || createdB.Run.ID != runB.ID {
		t.Fatalf("store B creation = %+v", createdB)
	}

	close(releaseMint)
	resA := <-aCh
	if resA.err == nil {
		t.Fatalf("store A Create() error = nil, want reservation lost; creation=%+v", resA.creation)
	}
	if resA.creation.Stored {
		t.Fatal("store A reported Stored = true after losing its reservation")
	}
	if strings.Contains(resA.err.Error(), "sk-crash-a-secret") {
		t.Fatalf("store A error leaked the minted key: %v", resA.err)
	}
	if _, err := storeB.Get(ctx, "run-crash-a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(run-crash-a) error = %v, want ErrNotFound", err)
	}
	gotB, err := storeB.Get(ctx, runB.ID)
	if err != nil {
		t.Fatalf("Get(run-crash-b) error: %v", err)
	}
	assertRunEqual(t, gotB, runB)
	if key, err := storeB.Key(ctx, runB.ID); err != nil || key != "sk-crash-b" {
		t.Fatalf("Key(run-crash-b) = %q, %v", key, err)
	}
	all, err := storeB.All(ctx)
	if err != nil || len(all) != 1 || all[0].ID != runB.ID {
		t.Fatalf("All() after lost-reservation recovery = %+v, %v", all, err)
	}
	var keys int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM run_keys`).Scan(&keys); err != nil {
		t.Fatal(err)
	}
	if keys != 1 {
		t.Fatalf("run_keys rows = %d, want 1", keys)
	}
	replayed, found, err := storeB.Replay(ctx, "idem-crash-mid", "hash-crash-mid")
	if err != nil || !found || replayed.Run.ID != runB.ID || replayed.Key != "sk-crash-b" {
		t.Fatalf("Replay() after recovery = %+v found=%v err=%v", replayed, found, err)
	}
}

func TestPostgresStoreCreationLeasesSerializeAndExpire(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()
	storeA := NewPostgresStoreWithOptions(db.Pool, PostgresStoreOptions{
		LeaseTTL:           150 * time.Millisecond,
		LeaseRenewInterval: 30 * time.Millisecond,
		LeasePollInterval:  10 * time.Millisecond,
	})
	storeB := NewPostgresStoreWithOptions(openStorePool(t, db.Schema), PostgresStoreOptions{
		LeaseTTL:           150 * time.Millisecond,
		LeaseRenewInterval: 30 * time.Millisecond,
		LeasePollInterval:  10 * time.Millisecond,
	})

	leaseA, err := storeA.LockCreate(ctx, "idem-lease")
	if err != nil {
		t.Fatalf("LockCreate(A) error: %v", err)
	}
	// Hold the lease past its TTL: the heartbeat must keep B locked out.
	time.Sleep(400 * time.Millisecond)
	blockedCtx, cancelBlocked := context.WithTimeout(ctx, 120*time.Millisecond)
	_, err = storeB.LockCreate(blockedCtx, "idem-lease")
	cancelBlocked()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LockCreate(B) while A holds lease error = %v, want deadline exceeded", err)
	}
	if err := leaseA.Validate(ctx); err != nil {
		t.Fatalf("Validate(A) while held error: %v", err)
	}

	leaseA.Release()
	acquireCtx, cancelAcquire := context.WithTimeout(ctx, 2*time.Second)
	leaseB, err := storeB.LockCreate(acquireCtx, "idem-lease")
	cancelAcquire()
	if err != nil {
		t.Fatalf("LockCreate(B) after release error: %v", err)
	}
	leaseB.Release()

	// An expired lease left by a crashed process is taken over.
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO run_create_locks (lock_key, owner_token, expires_at)
		VALUES ('create:crashed-key', 'dead-owner', now() - interval '1 second')`,
	); err != nil {
		t.Fatalf("seed expired lease: %v", err)
	}
	takeoverCtx, cancelTakeover := context.WithTimeout(ctx, 2*time.Second)
	leaseCrashed, err := storeA.LockCreate(takeoverCtx, "crashed-key")
	cancelTakeover()
	if err != nil {
		t.Fatalf("LockCreate() over expired lease error: %v", err)
	}
	if err := leaseCrashed.Validate(ctx); err != nil {
		t.Fatalf("Validate(crashed takeover) error: %v", err)
	}
	leaseCrashed.Release()
	var locks int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM run_create_locks`).Scan(&locks); err != nil {
		t.Fatal(err)
	}
	if locks != 0 {
		t.Fatalf("run_create_locks rows after release = %d, want 0", locks)
	}

	// The coding workspace lock uses the same lease mechanism.
	leaseWorkspace, err := storeA.LockWorkspaceCoding(ctx, "ws-lock")
	if err != nil {
		t.Fatalf("LockWorkspaceCoding() error: %v", err)
	}
	leaseWorkspace.Release()
}

func TestPostgresStoreLeaseHeartbeatFailureIsObservableAndFencesWrites(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()

	heartbeatErr := make(chan error, 4)
	storeA := NewPostgresStoreWithOptions(db.Pool, PostgresStoreOptions{
		LeaseTTL:           500 * time.Millisecond,
		LeaseRenewInterval: 30 * time.Millisecond,
		LeasePollInterval:  10 * time.Millisecond,
		OnLeaseError: func(lockKey string, err error) {
			if lockKey == "workspace-coding:ws-heartbeat" {
				select {
				case heartbeatErr <- err:
				default:
				}
			}
		},
	})
	storeB := NewPostgresStoreWithOptions(openStorePool(t, db.Schema), PostgresStoreOptions{
		LeaseTTL:           500 * time.Millisecond,
		LeaseRenewInterval: 30 * time.Millisecond,
		LeasePollInterval:  10 * time.Millisecond,
	})

	leaseA, err := storeA.LockWorkspaceCoding(ctx, "ws-heartbeat")
	if err != nil {
		t.Fatalf("LockWorkspaceCoding(A) error: %v", err)
	}
	defer leaseA.Release()

	// Simulate A losing its lease row to another owner; its heartbeat must
	// report the lost ownership and Validate must reject it.
	if _, err := db.Pool.Exec(ctx, `
		UPDATE run_create_locks
		SET owner_token = 'other-owner', expires_at = now() - interval '1 second'
		WHERE lock_key = 'workspace-coding:ws-heartbeat'`,
	); err != nil {
		t.Fatalf("steal workspace lease: %v", err)
	}
	select {
	case err := <-heartbeatErr:
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("heartbeat error = %v, want ErrLeaseLost", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("heartbeat did not report lost lease")
	}
	if err := leaseA.Validate(ctx); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Validate(stale lease) error = %v, want ErrLeaseLost", err)
	}

	// A stale lease token must not persist a coding run or remove the new
	// owner's lease row.
	staleCtx := WithWorkspaceLease(ctx, leaseA)
	_, err = storeA.Create(staleCtx, contractRun("run-stale", "ws-heartbeat"), "idem-stale", "hash-stale",
		func(context.Context) (string, error) { return "sk-stale-secret", nil })
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("Create(stale workspace lease) error = %v, want ErrLeaseLost", err)
	}
	all, err := storeA.All(ctx)
	if err != nil || len(all) != 0 {
		t.Fatalf("All() after stale create = %+v, %v, want none", all, err)
	}
	if _, found, err := storeA.Replay(ctx, "idem-stale", "hash-stale"); err != nil || found {
		t.Fatalf("Replay(stale create) = found:%v err:%v, want none", found, err)
	}
	var owner string
	if err := db.Pool.QueryRow(ctx, `
		SELECT owner_token FROM run_create_locks WHERE lock_key = 'workspace-coding:ws-heartbeat'`,
	).Scan(&owner); err != nil || owner != "other-owner" {
		t.Fatalf("workspace lease after stale release = %q, %v, want other-owner", owner, err)
	}

	// The current owner still acquires and validates the workspace lease.
	leaseB, err := storeB.LockWorkspaceCoding(ctx, "ws-heartbeat")
	if err != nil {
		t.Fatalf("LockWorkspaceCoding(B) error: %v", err)
	}
	leaseB.Release()
}

func TestPostgresStoreRuntimeRoleGrants(t *testing.T) {
	db := pgtest.New(t)
	db.Migrate(t)
	ctx := context.Background()
	runtimePool := db.RuntimePool(t, pgtest.RuntimeRole())
	store := NewPostgresStoreWithOptions(runtimePool, PostgresStoreOptions{
		LeaseTTL:                 2 * time.Second,
		LeaseRenewInterval:       500 * time.Millisecond,
		LeasePollInterval:        10 * time.Millisecond,
		ReservationLeaseTTL:      2 * time.Second,
		ReservationRenewInterval: 500 * time.Millisecond,
		ReservationPollInterval:  10 * time.Millisecond,
	})

	run := contractRun("run-runtime", "ws-runtime")
	created, err := store.Create(ctx, run, "idem-runtime", "hash-runtime",
		func(context.Context) (string, error) { return "sk-runtime", nil })
	if err != nil {
		t.Fatalf("runtime Create() error: %v", err)
	}
	if _, found, err := store.Replay(ctx, "idem-runtime", "hash-runtime"); err != nil || !found {
		t.Fatalf("runtime Replay() = found:%v err:%v", found, err)
	}
	if _, err := store.Get(ctx, run.ID); err != nil {
		t.Fatalf("runtime Get() error: %v", err)
	}
	if all, err := store.All(ctx); err != nil || len(all) != 1 {
		t.Fatalf("runtime All() = %d, %v", len(all), err)
	}
	if coding, err := store.CodingRuns(ctx, "ws-runtime"); err != nil || len(coding) != 1 {
		t.Fatalf("runtime CodingRuns() = %d, %v", len(coding), err)
	}
	updated := created.Run
	updated.Status = StatusSucceeded
	updated.UpdatedAt = updated.CreatedAt.Add(time.Second)
	if err := store.Update(ctx, updated); err != nil {
		t.Fatalf("runtime Update() error: %v", err)
	}
	if key, err := store.Key(ctx, run.ID); err != nil || key != "sk-runtime" {
		t.Fatalf("runtime Key() = %q, %v", key, err)
	}
	if err := store.ReleaseIdempotency(ctx, run.ID, "idem-runtime"); err != nil {
		t.Fatalf("runtime ReleaseIdempotency() error: %v", err)
	}
	second, err := store.Create(ctx, contractRun("run-runtime-2", "ws-runtime"), "idem-runtime", "hash-runtime",
		func(context.Context) (string, error) { return "sk-runtime-2", nil })
	if err != nil {
		t.Fatalf("runtime Create(second) error: %v", err)
	}
	keyLease, err := store.LockCreate(ctx, "idem-runtime-lock")
	if err != nil {
		t.Fatalf("runtime LockCreate() error: %v", err)
	}
	keyLease.Release()
	workspaceLock, err := store.LockWorkspaceCoding(ctx, "ws-runtime")
	if err != nil {
		t.Fatalf("runtime LockWorkspaceCoding() error: %v", err)
	}
	workspaceLock.Release()
	if err := store.Discard(ctx, second.Run.ID, "idem-runtime"); err != nil {
		t.Fatalf("runtime Discard() error: %v", err)
	}
	if _, err := store.Get(ctx, second.Run.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("runtime Get() after Discard error = %v, want ErrNotFound", err)
	}
}
