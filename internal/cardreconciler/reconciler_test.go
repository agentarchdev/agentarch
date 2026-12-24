package cardreconciler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/converter"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/metrics"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type fakeSource struct {
	runs     []runs.Run
	err      error
	gotSince time.Time
	gotUntil time.Time
}

func (f *fakeSource) RecentCardStageRuns(_ context.Context, since, until time.Time) ([]runs.Run, error) {
	f.gotSince, f.gotUntil = since, until
	if f.err != nil {
		return nil, f.err
	}
	return f.runs, nil
}

type fakeGateway struct {
	states  map[string]cardworkflow.CardState
	qerr    map[string]error
	signals []cardworkflow.CardEvent
	keys    []string
	serr    error
}

func (f *fakeGateway) QueryCard(_ context.Context, cardKey string) (cardworkflow.CardState, error) {
	if err := f.qerr[cardKey]; err != nil {
		return cardworkflow.CardState{}, err
	}
	state, ok := f.states[cardKey]
	if !ok {
		return cardworkflow.CardState{}, ErrCardNotRunning
	}
	return state, nil
}

func (f *fakeGateway) SignalCard(_ context.Context, cardKey string, event cardworkflow.CardEvent) error {
	if f.serr != nil {
		return f.serr
	}
	f.keys = append(f.keys, cardKey)
	f.signals = append(f.signals, event)
	return nil
}

func cardStageRun(id, cardKeyWorkspace, project, item, stage, status string, attempt int) runs.Run {
	return runs.Run{
		ID: id, WorkspaceID: cardKeyWorkspace,
		ExternalRef: &runs.ExternalRef{Provider: "github", Board: project, Item: item},
		Stage:       stage, Attempt: attempt, Status: runs.Status(status),
		UpdatedAt: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC),
	}
}

func TestReconcileOnceSignalsOnlyMatchingCardRuns(t *testing.T) {
	now := time.Date(2026, 4, 1, 12, 10, 0, 0, time.UTC)
	cardKey := "card-ws-7-PVTI_1"
	matching := cardStageRun("run-1", "ws", "7", "PVTI_1", "development", "succeeded", 1)
	advanced := cardStageRun("run-2", "ws", "7", "PVTI_2", "development", "succeeded", 1)
	otherRun := cardStageRun("run-3", "ws", "7", "PVTI_3", "development", "failed", 1)
	child := cardStageRun("run-child", "ws", "7", "PVTI_4", "development", "succeeded", 1)
	child.Parent = "card-ws-7-PVTI_1"
	noRef := runs.Run{ID: "run-no-ref", WorkspaceID: "ws", Stage: "development", Status: runs.StatusSucceeded}
	source := &fakeSource{runs: []runs.Run{matching, advanced, otherRun, child, noRef}}
	gateway := &fakeGateway{states: map[string]cardworkflow.CardState{
		// matching: current stage/attempt and run id match.
		cardKey: {
			Card:  cardworkflow.CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"},
			Stage: "development", Attempt: 1, Runs: map[string]string{"development": "run-1"},
		},
		// advanced card is already in Review; its run must not be re-applied.
		"card-ws-7-PVTI_2": {
			Card:  cardworkflow.CardRef{Workspace: "ws", Project: "7", Item: "PVTI_2"},
			Stage: "Review", Attempt: 1, Runs: map[string]string{"development": "run-2"},
		},
		// otherRun id does not match the card's recorded run for the stage.
		"card-ws-7-PVTI_3": {
			Card:  cardworkflow.CardRef{Workspace: "ws", Project: "7", Item: "PVTI_3"},
			Stage: "development", Attempt: 1, Runs: map[string]string{"development": "run-different"},
		},
	}}
	reconciler := New(Config{
		Source: source, Cards: gateway,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return now },
	})
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if len(gateway.signals) != 1 || len(gateway.keys) != 1 || gateway.keys[0] != cardKey {
		t.Fatalf("signals = %+v keys = %v, want one signal for %s", gateway.signals, gateway.keys, cardKey)
	}
	event := gateway.signals[0]
	if event.Kind != cardworkflow.EventReconcile || event.DeliveryID != "reconcile:run-1:succeeded" ||
		event.Reconcile == nil || event.Reconcile.RunID != "run-1" ||
		event.Reconcile.Status != "succeeded" || event.Reconcile.Stage != "development" ||
		event.Reconcile.Attempt != 1 || event.Principal.Resolution != "system" {
		t.Fatalf("event = %+v reconcile = %+v", event, event.Reconcile)
	}
	if !source.gotSince.Equal(now.Add(-DefaultLookback)) || !source.gotUntil.Equal(now) {
		t.Fatalf("source window = %s..%s", source.gotSince, source.gotUntil)
	}
}

func TestReconcileOnceSkipsUnavailableCardsAndSourceErrors(t *testing.T) {
	now := time.Date(2026, 4, 1, 12, 10, 0, 0, time.UTC)
	run := cardStageRun("run-1", "ws", "7", "PVTI_1", "development", "succeeded", 1)
	source := &fakeSource{err: errors.New("db unavailable")}
	reconciler := New(Config{Source: source, Cards: &fakeGateway{}, Now: func() time.Time { return now }})
	if err := reconciler.ReconcileOnce(context.Background()); err == nil {
		t.Fatal("ReconcileOnce hid the source error")
	}
	source.err = nil
	source.runs = []runs.Run{run}
	gateway := &fakeGateway{}
	reconciler = New(Config{Source: source, Cards: gateway, Now: func() time.Time { return now }})
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if len(gateway.signals) != 0 {
		t.Fatalf("signals = %+v, want none for unavailable card workflow", gateway.signals)
	}
	gateway.serr = errors.New("temporal down")
	gateway.states = map[string]cardworkflow.CardState{
		"card-ws-7-PVTI_1": {Stage: "development", Attempt: 1, Runs: map[string]string{"development": "run-1"}},
	}
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce with signal error: %v", err)
	}
}

type jsonValue struct{ data []byte }

func (v jsonValue) HasValue() bool         { return len(v.data) > 0 }
func (v jsonValue) Get(valuePtr any) error { return json.Unmarshal(v.data, valuePtr) }

type fakeTemporalClient struct {
	state      cardworkflow.CardState
	queryErr   error
	signalErr  error
	queryID    string
	queryType  string
	signalID   string
	signalName string
	signalArg  any
	calls      int
}

func (f *fakeTemporalClient) QueryWorkflow(_ context.Context, workflowID, _, queryType string, _ ...any) (converter.EncodedValue, error) {
	f.calls++
	f.queryID = workflowID
	f.queryType = queryType
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	data, err := json.Marshal(f.state)
	if err != nil {
		return nil, err
	}
	return jsonValue{data: data}, nil
}

func (f *fakeTemporalClient) SignalWorkflow(_ context.Context, workflowID, _, signalName string, arg any) error {
	f.signalID = workflowID
	f.signalName = signalName
	f.signalArg = arg
	return f.signalErr
}

func TestTemporalGatewayQueriesAndSignalsCard(t *testing.T) {
	client := &fakeTemporalClient{state: cardworkflow.CardState{Stage: "development"}}
	gateway := &TemporalGateway{Client: client}
	state, err := gateway.QueryCard(context.Background(), "card-1")
	if err != nil || state.Stage != "development" || client.queryID != "card-1" || client.queryType != cardworkflow.QueryCard {
		t.Fatalf("QueryCard = %+v err=%v query=%q/%q", state, err, client.queryID, client.queryType)
	}
	event := cardworkflow.CardEvent{Kind: cardworkflow.EventReconcile}
	if err := gateway.SignalCard(context.Background(), "card-1", event); err != nil {
		t.Fatalf("SignalCard: %v", err)
	}
	if client.signalID != "card-1" || client.signalName != cardworkflow.SignalCardEvent || client.signalArg == nil {
		t.Fatalf("signal = %q/%q/%v", client.signalID, client.signalName, client.signalArg)
	}
	client.queryErr = serviceerror.NewNotFound("workflow not found")
	if _, err := gateway.QueryCard(context.Background(), "card-1"); !errors.Is(err, ErrCardNotRunning) {
		t.Fatalf("query not-found error = %v, want ErrCardNotRunning", err)
	}
	client.signalErr = serviceerror.NewNotFound("workflow not found")
	if err := gateway.SignalCard(context.Background(), "card-1", event); !errors.Is(err, ErrCardNotRunning) {
		t.Fatalf("signal not-found error = %v, want ErrCardNotRunning", err)
	}
}

func TestReconcileRecordsStaleSLAAndAgeMetrics(t *testing.T) {
	now := time.Date(2026, 4, 1, 12, 10, 0, 0, time.UTC)
	run := cardStageRun("run-1", "ws", "7", "PVTI_1", "development", "succeeded", 1)
	run.UpdatedAt = now.Add(-10 * time.Minute)
	gateway := &fakeGateway{states: map[string]cardworkflow.CardState{
		"card-ws-7-PVTI_1": {Stage: "development", Attempt: 1, Runs: map[string]string{"development": "run-1"}},
	}}
	metricSet := metrics.New()
	reconciler := New(Config{
		Source: &fakeSource{runs: []runs.Run{run}}, Cards: gateway, Metrics: metricSet,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return now },
	})
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	families, err := metricSet.Gatherer().Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	found := false
	for _, family := range families {
		if family.GetName() != "agentarch_card_reconcile_total" {
			continue
		}
		for _, m := range family.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "result" && l.GetValue() == "stale" {
					found = true
					if got := m.GetCounter().GetValue(); got != 1 {
						t.Fatalf("stale reconcile count = %v, want 1", got)
					}
				}
			}
		}
	}
	if !found {
		t.Fatal("agentarch_card_reconcile_total{result=stale} was not published")
	}
}
