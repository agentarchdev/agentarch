package specialistreconcile

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/specialist"
)

type fakeSource struct {
	records []specialist.Record
	err     error
	since   time.Time
	limit   int
}

func (f *fakeSource) ListRecent(_ context.Context, since time.Time, limit int) ([]specialist.Record, error) {
	f.since, f.limit = since, limit
	if f.err != nil {
		return nil, f.err
	}
	return f.records, nil
}

type fakeSignaler struct {
	calls  int
	card   string
	events []cardworkflow.CardEvent
	err    error
}

func (f *fakeSignaler) SignalCard(_ context.Context, cardKey string, event cardworkflow.CardEvent) error {
	f.calls++
	f.card = cardKey
	f.events = append(f.events, event)
	return f.err
}

type fakeDecisions struct {
	handled map[string]bool
	err     error
	asked   []string
}

func (f *fakeDecisions) Has(_ context.Context, id string) (bool, error) {
	f.asked = append(f.asked, id)
	if f.err != nil {
		return false, f.err
	}
	return f.handled[id], nil
}

func sampleRecord(id string, createdAt time.Time) specialist.Record {
	return specialist.Record{
		ID: id, Workspace: "ws", Workflow: "security-review", WorkflowVersion: "v1",
		Trigger: specialist.TriggerColumn, TriggerKey: "review/1",
		CardKey: "card-ws-1-item-1", Status: specialist.ResultPass,
		CreatedAt: createdAt,
	}
}

func TestReconcileOnceSignalsUnhandledResults(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	record := sampleRecord("spec-1", now.Add(-time.Hour))
	source := &fakeSource{records: []specialist.Record{record}}
	signaler := &fakeSignaler{}
	decisions := &fakeDecisions{handled: map[string]bool{}}
	r := New(Config{
		Source: source, Signaler: signaler, Decisions: decisions,
		Now: func() time.Time { return now },
	})
	if err := r.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce() unexpected error: %v", err)
	}
	if signaler.calls != 1 || signaler.card != record.CardKey {
		t.Fatalf("signaler = %+v", signaler)
	}
	event := signaler.events[0]
	if event.DeliveryID != "specialist-result:spec-1" ||
		event.Kind != cardworkflow.EventSpecialistResult ||
		event.Specialist == nil || event.Specialist.ResultID != "spec-1" ||
		event.Specialist.Workflow != "security-review" || event.Specialist.Status != "pass" {
		t.Fatalf("event = %+v", event)
	}
	if len(decisions.asked) != 1 || decisions.asked[0] != "specialist_result:spec-1" {
		t.Fatalf("decision checks = %v", decisions.asked)
	}
	if !source.since.Equal(now.Add(-DefaultLookback)) || source.limit != maxCandidates {
		t.Fatalf("source args = %v/%d", source.since, source.limit)
	}

	// Second sweep before cooldown does not re-signal the same result.
	if err := r.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce(second) unexpected error: %v", err)
	}
	if signaler.calls != 1 {
		t.Fatalf("signaler calls = %d, want 1 during cooldown", signaler.calls)
	}
	// After cooldown it can signal again; still unhandled.
	r.now = func() time.Time { return now.Add(DefaultCooldown + time.Second) }
	if err := r.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce(cooldown) unexpected error: %v", err)
	}
	if signaler.calls != 2 {
		t.Fatalf("signaler calls = %d, want 2 after cooldown", signaler.calls)
	}
}

func TestReconcileOnceSkipsHandledAndInvalidRecords(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	handled := sampleRecord("spec-handled", now.Add(-time.Minute))
	noCard := sampleRecord("spec-nocard", now.Add(-time.Minute))
	noCard.CardKey = ""
	record := sampleRecord("spec-ok", now.Add(-time.Minute))
	source := &fakeSource{records: []specialist.Record{handled, noCard, record}}
	signaler := &fakeSignaler{}
	decisions := &fakeDecisions{handled: map[string]bool{"specialist_result:spec-handled": true}}
	r := New(Config{Source: source, Signaler: signaler, Decisions: decisions, Now: func() time.Time { return now }})
	if err := r.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce() unexpected error: %v", err)
	}
	if signaler.calls != 1 || len(signaler.events) != 1 ||
		signaler.events[0].Specialist.ResultID != "spec-ok" {
		t.Fatalf("signals = %+v, want only spec-ok", signaler.events)
	}
}

func TestReconcileOnceLogsAndContinuesOnPerRecordErrors(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	source := &fakeSource{records: []specialist.Record{
		sampleRecord("spec-1", now.Add(-time.Minute)),
		sampleRecord("spec-2", now.Add(-time.Minute)),
	}}
	signaler := &fakeSignaler{err: errors.New("temporal unavailable")}
	r := New(Config{Source: source, Signaler: signaler, Now: func() time.Time { return now }})
	if err := r.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce() unexpected error: %v", err)
	}
	if signaler.calls != 2 {
		t.Fatalf("signaler calls = %d, want both records attempted", signaler.calls)
	}
	// A failed signal is not remembered, so the next sweep retries it.
	signaler.err = nil
	if err := r.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce(retry) unexpected error: %v", err)
	}
	if signaler.calls != 4 {
		t.Fatalf("signaler calls = %d, want retry of both", signaler.calls)
	}

	source.err = errors.New("database unavailable")
	if err := r.ReconcileOnce(context.Background()); !errors.Is(err, source.err) {
		t.Fatalf("ReconcileOnce(source error) = %v, want source error", err)
	}
}
