package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/agentarchdev/agentarch/internal/boardroute"
	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/delivery"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/httpapi"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

const hookSecret = "hook-secret"

type fakeStarter struct {
	mu     sync.Mutex
	inputs []cardworkflow.Input
	events []cardworkflow.CardEvent
	err    error
}

func (f *fakeStarter) SignalWithStart(_ context.Context, in cardworkflow.Input, event cardworkflow.CardEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.inputs = append(f.inputs, in)
	f.events = append(f.events, event)
	return nil
}

func (f *fakeStarter) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.inputs)
}

type fakeDeliveries struct {
	mu      sync.Mutex
	handled map[string]bool
	err     error
}

func (f *fakeDeliveries) Record(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, f.err
	}
	if f.handled == nil {
		f.handled = map[string]bool{}
	}
	if f.handled[id] {
		return false, nil
	}
	f.handled[id] = true
	return true, nil
}

func (f *fakeDeliveries) RecordIntake(_ context.Context, intake delivery.Intake) (bool, error) {
	return f.Record(context.Background(), intake.DeliveryID)
}

func (f *fakeDeliveries) Handled(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, f.err
	}
	return f.handled[id], nil
}

func routedIndex(t *testing.T) *boardroute.Index {
	t.Helper()
	lessons := []lesson.Lesson{{
		ID: "L-01J9Z6K3Q8", Workspace: "ws-a", Role: lesson.RoleLeader,
		Text: "Add the unknown-key test beside the loader.", Digest: "digest-router",
	}}
	timeout := 2400
	index, err := boardroute.Build("github", []factory.Snapshot{{
		Workspace: "ws-a",
		Version:   "v-1",
		Settings: factory.Settings{
			Board:  &factory.BoardSettings{Provider: "github", ProjectNumber: "7"},
			Policy: &factory.Policy{Timeout: &factory.TimeoutPolicy{DefaultSeconds: &timeout, MaxSeconds: &timeout}},
		},
		Lessons: lessons,
		Squad: &factory.Squad{
			Leader:  "lead",
			Members: []factory.SquadMember{{Role: "writer", Agent: "coder"}},
			Stages: []factory.SquadStage{{
				Column: "development", Action: factory.SquadActionAgent, Role: "writer",
			}},
		},
		Members: &factory.MemberDirectory{Members: []factory.Member{
			{ID: "alice", DisplayName: "Alice", GitHubLogins: []string{"alice", "Alice-Old"}},
			{ID: "bob", DisplayName: "Bob", GitHubLogins: []string{"bob"}},
		}},
		Agents: map[string]factory.SnapshotAgent{
			"lead": {Name: "lead", Model: "deepseek-flash", Instructions: "plan the card"},
		},
	}})
	if err != nil {
		t.Fatalf("boardroute.Build() unexpected error: %v", err)
	}
	return index
}

const hookPayload = `{
  "action": "edited",
  "project_number": "7",
  "projects_v2_item": {"node_id": "PVTI_1", "content": {"node_id": "I_1"}},
  "changes": {"field_value": {"field_name": "Status", "from": "Backlog", "to": "development"}},
  "sender": {"login": "alice"}
}`

func hookHarness(t *testing.T, mutate func(*httpapi.Deps)) (*harness, *fakeStarter, *fakeDeliveries) {
	t.Helper()
	starter := &fakeStarter{}
	deliveries := &fakeDeliveries{}
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) {
		d.HookSecret = []byte(hookSecret)
		d.BoardRoutes = routedIndex(t)
		d.CardStarter = starter
		d.Deliveries = deliveries
		if mutate != nil {
			mutate(d)
		}
	})
	return h, starter, deliveries
}

func hookDo(t *testing.T, handler http.Handler, secret, deliveryID string, body string) *httptest.ResponseRecorder {
	t.Helper()
	return hookDoSigned(t, handler, secret, deliveryID, body, body)
}

// hookDoSigned signs signedBody but sends body. They differ only in the
// tampering test, where a valid signature must not cover a changed body.
func hookDoSigned(t *testing.T, handler http.Handler, secret, deliveryID, body, signedBody string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest("POST", "/v1/hooks/github", strings.NewReader(body))
	if secret != "" {
		request.Header.Set(webhook.SignatureHeader, webhook.Sign([]byte(secret), []byte(signedBody)))
	}
	if deliveryID != "" {
		request.Header.Set(webhook.DeliveryHeader, deliveryID)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestHookAcceptsASignedEvent(t *testing.T) {
	h, starter, _ := hookHarness(t, nil)
	response := hookDo(t, h.handler, hookSecret, "delivery-1", hookPayload)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
	}
	if starter.count() != 1 {
		t.Fatalf("signalled %d cards, want one", starter.count())
	}
	input := starter.inputs[0]
	if input.Card.Workspace != "ws-a" || input.Card.Project != "7" || input.Card.Item != "PVTI_1" {
		t.Fatalf("card = %+v, want ws-a project 7 item PVTI_1", input.Card)
	}
	if input.PolicyVersion != "v-1" || input.Squad.Leader != "lead" {
		t.Fatalf("policy = %+v, want the routed snapshot", input)
	}
	// The leader the squad names travels with the card, so a leader stage calls
	// the model and prompt this card was pinned to.
	if input.Leader.Agent != "lead" || input.Leader.Model != "deepseek-flash" ||
		input.Leader.Instructions != "plan the card" {
		t.Fatalf("leader = %+v, want the snapshot's leader agent", input.Leader)
	}
	column, ok := input.Columns["development"]
	if !ok || column.Stage.Action != factory.SquadActionAgent {
		t.Fatalf("columns = %+v, want the squad's development stage", input.Columns)
	}
	// The lessons and policy the card was pinned to travel with the card, so
	// the leader turn selects from the same snapshot as every other stage.
	if len(input.Lessons) != 1 || input.Lessons[0].ID != "L-01J9Z6K3Q8" || input.Lessons[0].Digest != "digest-router" {
		t.Fatalf("lessons = %+v, want the routed snapshot's lessons", input.Lessons)
	}
	if input.Policy == nil || input.Policy.Timeout == nil || *input.Policy.Timeout.DefaultSeconds != 2400 {
		t.Fatalf("policy = %+v, want the routed snapshot's policy", input.Policy)
	}
	event := starter.events[0]
	if event.DeliveryID != "delivery-1" || event.To != "development" || event.Actor != "alice" {
		t.Fatalf("event = %+v, want the decoded move", event)
	}
}

func TestHookRefusesAnUnsignedEvent(t *testing.T) {
	h, starter, _ := hookHarness(t, nil)
	for _, tt := range []struct {
		name       string
		secret     string
		body       string
		signedBody string
	}{
		{name: "no signature", secret: "", body: hookPayload, signedBody: hookPayload},
		{name: "wrong secret", secret: "other", body: hookPayload, signedBody: hookPayload},
		{
			name:       "body changed after signing",
			secret:     hookSecret,
			body:       hookPayload + " ",
			signedBody: hookPayload,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			response := hookDoSigned(t, h.handler, tt.secret, "delivery-1", tt.body, tt.signedBody)
			if response.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", response.Code)
			}
		})
	}
	if starter.count() != 0 {
		t.Fatalf("signalled %d cards for unsigned events, want none", starter.count())
	}
}

func TestHookAnswersADuplicateWithoutSignalling(t *testing.T) {
	h, starter, deliveries := hookHarness(t, nil)
	if _, err := deliveries.Record(context.Background(), "delivery-1"); err != nil {
		t.Fatalf("Record() unexpected error: %v", err)
	}
	response := hookDo(t, h.handler, hookSecret, "delivery-1", hookPayload)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}
	if starter.count() != 0 {
		t.Fatalf("signalled %d cards for a recorded delivery, want none", starter.count())
	}
}

func TestHookIgnoresAnUnknownBoard(t *testing.T) {
	h, starter, _ := hookHarness(t, nil)
	body := strings.Replace(hookPayload, `"project_number": "7"`, `"project_number": "99"`, 1)
	response := hookDo(t, h.handler, hookSecret, "delivery-1", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}
	if starter.count() != 0 {
		t.Fatalf("signalled %d cards for an unknown board, want none", starter.count())
	}
}

func TestHookAnswersANonColumnDelivery(t *testing.T) {
	h, starter, _ := hookHarness(t, nil)
	body := strings.Replace(hookPayload, `"action": "edited"`, `"action": "created"`, 1)
	response := hookDo(t, h.handler, hookSecret, "delivery-1", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}
	if starter.count() != 0 {
		t.Fatalf("signalled %d cards for a non-column delivery, want none", starter.count())
	}
}

func TestHookRequiresADeliveryID(t *testing.T) {
	h, starter, _ := hookHarness(t, nil)
	response := hookDo(t, h.handler, hookSecret, "", hookPayload)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.Code)
	}
	if starter.count() != 0 {
		t.Fatalf("signalled %d cards without a delivery id, want none", starter.count())
	}
}

func TestHookIsUnavailableWithoutASecret(t *testing.T) {
	h, _, _ := hookHarness(t, func(d *httpapi.Deps) { d.HookSecret = nil })
	response := hookDo(t, h.handler, "", "delivery-1", hookPayload)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.Code)
	}
}

func TestHookReportsADeliveryRecordFailure(t *testing.T) {
	h, starter, deliveries := hookHarness(t, nil)
	deliveries.err = errors.New("store down")
	response := hookDo(t, h.handler, hookSecret, "delivery-1", hookPayload)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", response.Code)
	}
	if starter.count() != 0 {
		t.Fatalf("signalled %d cards after a record failure, want none", starter.count())
	}
}

func TestHookReportsASignalFailure(t *testing.T) {
	h, starter, _ := hookHarness(t, nil)
	starter.err = errors.New("temporal down")
	response := hookDo(t, h.handler, hookSecret, "delivery-1", hookPayload)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", response.Code)
	}
}

// An organization webhook sends `ping` when it is created. A verified event the
// board does not act on is accepted: answering 400 marks a healthy hook as
// failing in the organization's delivery log, which is what a real delivery
// showed before this was handled.
func TestHookAcceptsAVerifiedEventItDoesNotActOn(t *testing.T) {
	h, starter, _ := hookHarness(t, nil)
	body := `{"zen":"Keep it logically awesome.","hook_id":724329741,"hook":{"type":"Organization"}}`
	request := httptest.NewRequest("POST", "/v1/hooks/github", strings.NewReader(body))
	request.Header.Set(webhook.SignatureHeader, webhook.Sign([]byte(hookSecret), []byte(body)))
	request.Header.Set(webhook.DeliveryHeader, "ping-delivery")
	request.Header.Set(webhook.EventHeader, "ping")
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", recorder.Code, recorder.Body.String())
	}
	if starter.count() != 0 {
		t.Fatalf("signalled %d cards for a ping, want none", starter.count())
	}
}
