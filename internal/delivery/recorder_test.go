package delivery

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/principal"
)

const testNamespace = "control-plane"

func TestRecordIsFirstThenDuplicate(t *testing.T) {
	client := fake.NewSimpleClientset()
	recorder := K8s{Client: client, Namespace: testNamespace}
	ctx := context.Background()

	first, err := recorder.Record(ctx, "72d3162e-cc78-11e3-81ab-4c9367dc0958")
	if err != nil {
		t.Fatalf("Record() unexpected error: %v", err)
	}
	if !first {
		t.Fatal("Record() reported a duplicate for a new delivery")
	}

	second, err := recorder.Record(ctx, "72d3162e-cc78-11e3-81ab-4c9367dc0958")
	if err != nil {
		t.Fatalf("Record() unexpected error: %v", err)
	}
	if second {
		t.Fatal("Record() reported a first delivery for a duplicate")
	}
}

func TestRecordWritesTheProviderID(t *testing.T) {
	client := fake.NewSimpleClientset()
	recorder := K8s{Client: client, Namespace: testNamespace}
	const id = "delivery-1"
	if _, err := recorder.Record(context.Background(), id); err != nil {
		t.Fatalf("Record() unexpected error: %v", err)
	}
	object, err := client.CoreV1().ConfigMaps(testNamespace).
		Get(context.Background(), Name(id), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	if object.Annotations[AnnotationID] != id {
		t.Fatalf("annotation %q = %q, want %q", AnnotationID, object.Annotations[AnnotationID], id)
	}
	if object.Labels[LabelKind] != LabelKindValue {
		t.Fatalf("label %q = %q, want %q", LabelKind, object.Labels[LabelKind], LabelKindValue)
	}
}

func TestHandledDoesNotWrite(t *testing.T) {
	client := fake.NewSimpleClientset()
	recorder := K8s{Client: client, Namespace: testNamespace}
	ctx := context.Background()

	handled, err := recorder.Handled(ctx, "d1")
	if err != nil {
		t.Fatalf("Handled() unexpected error: %v", err)
	}
	if handled {
		t.Fatal("Handled() reported an unrecorded delivery as handled")
	}
	if _, err := client.CoreV1().ConfigMaps(testNamespace).
		Get(ctx, Name("d1"), metav1.GetOptions{}); err == nil {
		t.Fatal("Handled() wrote a record")
	}

	if _, err := recorder.Record(ctx, "d1"); err != nil {
		t.Fatalf("Record() unexpected error: %v", err)
	}
	handled, err = recorder.Handled(ctx, "d1")
	if err != nil {
		t.Fatalf("Handled() unexpected error: %v", err)
	}
	if !handled {
		t.Fatal("Handled() missed a recorded delivery")
	}
}

func TestRecordIntakeWritesOnceAndNeverRewrites(t *testing.T) {
	client := fake.NewSimpleClientset()
	recorder := K8s{Client: client, Namespace: testNamespace}
	ctx := context.Background()
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	intake := Intake{
		DeliveryID: "d-intake",
		Provider:   "github",
		Event:      "projects_v2_item",
		Action:     "edited",
		Sender:     Sender{Login: "alice", Type: "User", ID: "1"},
		Principal: principal.Resolve("ws-1", "alice", "User", factory.MemberDirectory{Members: []factory.Member{{
			ID: "alice", DisplayName: "Alice", GitHubLogins: []string{"alice"},
		}}}),
		Card: CardTarget{Workspace: "ws-1", Provider: "github", Project: "7", Item: "PVTI_1"},
		Command: &CommandFacts{
			Kind: "answer", QuestionID: "q-1", OptionID: "a", Reason: "because",
			CommentID: "42", Repository: "agentarchdev/agentarch", Valid: true,
		},
		PayloadDigest: "abc",
		ReceivedAt:    at,
		Outcome:       "accepted",
	}
	first, err := recorder.RecordIntake(ctx, intake)
	if err != nil || !first {
		t.Fatalf("RecordIntake(first) = %v, %v, want true nil", first, err)
	}
	object, err := client.CoreV1().ConfigMaps(testNamespace).Get(ctx, Name("d-intake"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	var stored Intake
	if err := json.Unmarshal([]byte(object.Data[DataRecord]), &stored); err != nil {
		t.Fatalf("decode record: %v", err)
	}
	if stored.Principal.Kind != principal.KindMember || stored.Principal.ID != "alice" ||
		stored.Event != "projects_v2_item" || stored.Card.Item != "PVTI_1" {
		t.Fatalf("stored intake = %+v, want the resolved principal and card target", stored)
	}
	if stored.Command == nil || stored.Command.Kind != "answer" || stored.Command.QuestionID != "q-1" ||
		stored.Command.OptionID != "a" || stored.Command.Reason != "because" ||
		stored.Command.CommentID != "42" || stored.Command.Repository != "agentarchdev/agentarch" ||
		!stored.Command.Valid {
		t.Fatalf("stored command facts = %+v, want the parsed answer facts", stored.Command)
	}
	before := object.Data[DataRecord]

	changed := intake
	changed.Outcome = "changed"
	second, err := recorder.RecordIntake(ctx, changed)
	if err != nil || second {
		t.Fatalf("RecordIntake(duplicate) = %v, %v, want false nil", second, err)
	}
	again, err := client.CoreV1().ConfigMaps(testNamespace).Get(ctx, Name("d-intake"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(again) unexpected error: %v", err)
	}
	if again.Data[DataRecord] != before {
		t.Fatal("a duplicate intake rewrote the first record")
	}
	if handled, err := recorder.Handled(ctx, "d-intake"); err != nil || !handled {
		t.Fatalf("Handled() = %v, %v, want true nil", handled, err)
	}
}

func TestRecordRefusesAnEmptyID(t *testing.T) {
	recorder := K8s{Client: fake.NewSimpleClientset(), Namespace: testNamespace}
	if _, err := recorder.Record(context.Background(), "  "); err == nil {
		t.Fatal("Record() accepted an empty delivery id")
	}
}

// Two deliveries that differ only after the hash is truncated into the name
// keep separate records. The name is derived, never truncated to an empty
// string.
func TestNameIsStableAndSeparate(t *testing.T) {
	first := Name("a")
	second := Name("b")
	if first == second {
		t.Fatal("two delivery ids share a record name")
	}
	if first != Name("a") {
		t.Fatal("the record name is not stable for one id")
	}
	if len(first) > 253 {
		t.Fatalf("name %q is longer than a Kubernetes object name allows", first)
	}
}
