package runs

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestQueueStoreContract(t *testing.T) {
	forEachStore(t, func(t *testing.T, store Store) {
		queuedStore, ok := store.(QueueStore)
		if !ok {
			t.Fatalf("store %T does not implement QueueStore", store)
		}
		run := contractRun("run-queued-1", "ws-queue")
		run.Status = StatusQueued
		run.Queued = &QueuedDispatch{Namespace: "control-plane", Timeout: time.Minute, KeyDuration: 2 * time.Minute}
		created, err := queuedStore.Queue(context.Background(), run, "idem-queue", "hash-queue")
		if err != nil || created.Run.Status != StatusQueued || created.Key != "" {
			t.Fatalf("Queue() = %+v, %v", created, err)
		}
		replayed, found, err := store.Replay(context.Background(), "idem-queue", "hash-queue")
		if err != nil || !found || replayed.Run.ID != run.ID || replayed.Key != "" {
			t.Fatalf("Replay(queued) = %+v, %v, %v", replayed, found, err)
		}
		if _, _, err := store.Replay(context.Background(), "idem-queue", "different-hash"); err != ErrIdempotencyConflict {
			t.Fatalf("Replay conflict = %v, want ErrIdempotencyConflict", err)
		}
		list, err := queuedStore.ListQueued(context.Background())
		if err != nil || len(list) != 1 || list[0].ID != run.ID {
			t.Fatalf("ListQueued() = %+v, %v", list, err)
		}
		started, claimed, err := queuedStore.StartQueued(
			context.Background(), run.ID, "sk-queued-key", ConcurrencyLimits{}, time.Now().UTC())
		if err != nil || !claimed || started.Status != StatusPending || started.Queued != nil {
			t.Fatalf("StartQueued() = %+v, %v, %v", started, claimed, err)
		}
		key, err := store.Key(context.Background(), run.ID)
		if err != nil || key != "sk-queued-key" {
			t.Fatalf("Key() = %q, %v", key, err)
		}
		if _, claimed, err := queuedStore.StartQueued(
			context.Background(), run.ID, "sk-second", ConcurrencyLimits{}, time.Now().UTC()); err != nil || claimed {
			t.Fatalf("second StartQueued claimed=%v err=%v, want false", claimed, err)
		}
	})
}

func TestQueueStoreEnforcesLimitsAndAdmission(t *testing.T) {
	forEachStore(t, func(t *testing.T, store Store) {
		queuedStore, ok := store.(QueueStore)
		if !ok {
			t.Fatalf("store %T does not implement QueueStore", store)
		}
		limits := ConcurrencyLimits{MaxRuns: 1}
		active := contractRun("run-queue-active", "ws-queue-limit")
		active.Parent = ""
		active.Stage = ""
		if _, err := store.Create(context.Background(), active, "idem-active", "hash-active",
			func(context.Context) (string, error) { return "sk-active", nil }); err != nil {
			t.Fatalf("Create(active): %v", err)
		}
		queued := contractRun("run-queue-waiting", "ws-queue-limit")
		queued.Parent = ""
		queued.Stage = ""
		queued.Queued = &QueuedDispatch{Namespace: "control-plane", Timeout: time.Minute, KeyDuration: 2 * time.Minute}
		if _, err := queuedStore.Queue(context.Background(), queued, "idem-waiting", "hash-waiting"); err != nil {
			t.Fatalf("Queue(): %v", err)
		}
		admitted, err := queuedStore.AdmitQueued(context.Background(), queued.ID, limits)
		if err != nil || admitted {
			t.Fatalf("AdmitQueued(full) = %v, %v; want false", admitted, err)
		}
		if _, claimed, err := queuedStore.StartQueued(
			context.Background(), queued.ID, "sk-waiting", limits, time.Now().UTC()); err != nil || claimed {
			t.Fatalf("StartQueued(full) claimed=%v err=%v, want false", claimed, err)
		}
		if key, err := store.Key(context.Background(), queued.ID); !errors.Is(err, ErrNotFound) || key != "" {
			t.Fatalf("Key(blocked) = %q, %v; want no key", key, err)
		}
		active.Status = StatusSucceeded
		if err := store.Update(context.Background(), active); err != nil {
			t.Fatalf("Update(active): %v", err)
		}
		admitted, err = queuedStore.AdmitQueued(context.Background(), queued.ID, limits)
		if err != nil || !admitted {
			t.Fatalf("AdmitQueued(free) = %v, %v; want true", admitted, err)
		}
		started, claimed, err := queuedStore.StartQueued(
			context.Background(), queued.ID, "sk-waiting", limits, time.Now().UTC())
		if err != nil || !claimed || started.Status != StatusPending {
			t.Fatalf("StartQueued(free) = %+v, %v, %v; want started", started, claimed, err)
		}
	})
}
