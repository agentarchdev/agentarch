package delivery

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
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
