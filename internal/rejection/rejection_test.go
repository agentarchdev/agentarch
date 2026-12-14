package rejection

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

const testNamespace = "control-plane"

func testSignal() Signal {
	return Signal{
		RejectionID:      ID(SourcePullRequestReview, "456"),
		Source:           SourcePullRequestReview,
		ProviderEventKey: "456",
		DeliveryID:       "delivery-review",
		Workspace:        "agentarch",
		RunID:            "11111111-1111-4111-8111-111111111111",
		Repository:       "agentarchdev/agentarch",
		PullRequest:      123,
		PullRequestURL:   "https://github.com/agentarchdev/agentarch/pull/123",
		ReviewID:         456,
		Reviewer:         "alice",
		ReceivedAt:       time.Date(2026, 12, 13, 15, 1, 0, 0, time.UTC),
		Disposition:      DispositionReviewChangesRequested,
	}
}

func testRecord() Record {
	return Record{
		ID:            ID(SourcePullRequestReview, "456"),
		Workspace:     "agentarch",
		Source:        TriggerPRChangesRequested,
		Trigger:       TriggerPRChangesRequested,
		Status:        StatusRecorded,
		RunID:         "11111111-1111-4111-8111-111111111111",
		ClaimID:       "card-agentarch-1-PVTI_1",
		Stage:         "Review",
		Role:          "implementation",
		Card:          "https://github.com/agentarchdev/agentarch/issues/1",
		PullRequest:   "https://github.com/agentarchdev/agentarch/pull/123",
		ReviewID:      456,
		ReviewURL:     "https://github.com/agentarchdev/agentarch/pull/123#pullrequestreview-456",
		DeliveryID:    "delivery-review",
		ReviewedBy:    "alice",
		ReviewedAt:    time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC),
		Reason:        "The loader test only covers the happy path; add the unknown-key case.",
		ReasonPresent: true,
		CreatedAt:     time.Date(2026, 12, 13, 15, 2, 0, 0, time.UTC),
	}
}

func TestIDIsDeterministicUppercaseAndSharedByReviewAndDismissal(t *testing.T) {
	id := ID(SourcePullRequestReview, "456")
	if id != RejectionID(SourcePullRequestReview, "456") {
		t.Fatal("ID and RejectionID disagree")
	}
	if !strings.HasPrefix(id, "R-") || id != strings.ToUpper(id) {
		t.Fatalf("id = %q, want R- and uppercase", id)
	}
	if id != ID(SourcePullRequestReview, " 456 ") {
		t.Fatalf("id = %q, whitespace in key changed it", id)
	}
	if id == ID(SourcePullRequestReview, "457") {
		t.Fatal("two review ids share a rejection id")
	}
	if id == ID(SourcePullRequest, "456") {
		t.Fatal("different sources share a rejection id")
	}
	if id == "" || len(id) > 128 {
		t.Fatalf("id length = %d, want bounded", len(id))
	}
}

func TestSignalRecordGetAndDuplicate(t *testing.T) {
	client := fake.NewSimpleClientset()
	recorder := K8s{Client: client, Namespace: testNamespace}
	ctx := context.Background()
	signal := testSignal()
	first, err := recorder.RecordSignal(ctx, signal)
	if err != nil {
		t.Fatalf("RecordSignal() unexpected error: %v", err)
	}
	if !first {
		t.Fatal("RecordSignal() reported a duplicate for a new event")
	}
	second, err := recorder.RecordSignal(ctx, signal)
	if err != nil {
		t.Fatalf("duplicate RecordSignal() unexpected error: %v", err)
	}
	if second {
		t.Fatal("duplicate RecordSignal() reported first")
	}
	got, err := recorder.GetSignal(ctx, signal.EventKey())
	if err != nil {
		t.Fatalf("GetSignal(event key) unexpected error: %v", err)
	}
	if got.RejectionID != signal.RejectionID || got.RunID != signal.RunID ||
		got.Disposition != signal.Disposition || got.ReviewID != signal.ReviewID {
		t.Fatalf("GetSignal = %+v, want %+v", got, signal)
	}
	gotByID, err := recorder.GetSignal(ctx, signal.RejectionID)
	if err != nil {
		t.Fatalf("GetSignal(rejection id) unexpected error: %v", err)
	}
	if gotByID.RejectionID != signal.RejectionID {
		t.Fatalf("GetSignal(rejection id) = %+v", gotByID)
	}
	object, err := client.CoreV1().ConfigMaps(testNamespace).
		Get(ctx, SignalName(SourcePullRequestReview, "456"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read signal ConfigMap: %v", err)
	}
	if object.Labels[LabelKind] != LabelSignal || object.Annotations[AnnotationKind] != LabelSignal {
		t.Fatalf("labels/annotations = %v / %v, want signal kind", object.Labels, object.Annotations)
	}
	if object.Annotations[AnnotationID] != signal.RejectionID {
		t.Fatalf("annotation id = %q, want %q", object.Annotations[AnnotationID], signal.RejectionID)
	}
	if _, ok := object.Data[DataRecord]; !ok {
		t.Fatalf("signal data keys = %v, want %q", object.Data, DataRecord)
	}
}

func TestRejectionRecordCreateGetDuplicate(t *testing.T) {
	client := fake.NewSimpleClientset()
	recorder := K8s{Client: client, Namespace: testNamespace}
	ctx := context.Background()
	record := testRecord()
	first, err := recorder.RecordRejection(ctx, record)
	if err != nil || !first {
		t.Fatalf("RecordRejection() = %v, %v; want true, nil", first, err)
	}
	second, err := recorder.RecordRejection(ctx, record)
	if err != nil || second {
		t.Fatalf("duplicate RecordRejection() = %v, %v; want false, nil", second, err)
	}
	got, err := recorder.GetRejection(ctx, record.ID)
	if err != nil {
		t.Fatalf("GetRejection() unexpected error: %v", err)
	}
	if got.ID != record.ID || got.Reason != record.Reason || !got.ReasonPresent ||
		got.ReviewURL != record.ReviewURL || got.Status != StatusRecorded {
		t.Fatalf("GetRejection() = %+v, want %+v", got, record)
	}
	if _, err := recorder.GetRejection(ctx, ID(SourcePullRequestReview, "999")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRejection(missing) = %v, want ErrNotFound", err)
	}
	// A record past the reason cap is refused.
	oversized := record
	oversized.ID = ID(SourcePullRequestReview, "457")
	oversized.Reason = strings.Repeat("x", MaxReasonChars+1)
	if _, err := recorder.RecordRejection(ctx, oversized); err == nil || !strings.Contains(err.Error(), "reason") {
		t.Fatalf("RecordRejection(oversized reason) = %v, want a reason bound error", err)
	}
}

func TestOutcomeRecordCreateGetDuplicate(t *testing.T) {
	client := fake.NewSimpleClientset()
	recorder := K8s{Client: client, Namespace: testNamespace}
	ctx := context.Background()
	outcome := Outcome{
		RejectionID:      ID(SourcePullRequestReview, "456"),
		Status:           OutcomeCandidate,
		Reason:           "one reusable rule",
		Candidate:        map[string]any{"text": "Add the unknown-key test beside the loader."},
		Model:            "deepseek-flash",
		KeyAlias:         "lesson-R-456",
		KeyRevoked:       true,
		SpendUSD:         0.01,
		SpendKnown:       true,
		PromptTokens:     100,
		CompletionTokens: 20,
		At:               time.Date(2026, 12, 13, 15, 3, 0, 0, time.UTC),
	}
	first, err := recorder.RecordOutcome(ctx, outcome)
	if err != nil || !first {
		t.Fatalf("RecordOutcome() = %v, %v; want true, nil", first, err)
	}
	second, err := recorder.RecordOutcome(ctx, outcome)
	if err != nil || second {
		t.Fatalf("duplicate RecordOutcome() = %v, %v; want false, nil", second, err)
	}
	got, err := recorder.GetOutcome(ctx, outcome.RejectionID)
	if err != nil {
		t.Fatalf("GetOutcome() unexpected error: %v", err)
	}
	if got.Status != OutcomeCandidate || !got.KeyRevoked || got.KeyAlias != "lesson-R-456" ||
		got.PromptTokens != 100 || !got.At.Equal(outcome.At) {
		t.Fatalf("GetOutcome() = %+v, want %+v", got, outcome)
	}
}

func TestPruneDeletesOldRejectionObjectsOnly(t *testing.T) {
	client := fake.NewSimpleClientset()
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	recorder := K8s{Client: client, Namespace: testNamespace, Now: func() time.Time { return now }}
	ctx := context.Background()
	old := now.Add(-Retention - time.Hour)
	fresh := now.Add(-Retention + time.Hour)

	oldSignal := testSignal()
	oldSignal.ReceivedAt = old
	oldSignal.ProviderEventKey = "1"
	oldSignal.RejectionID = ID(SourcePullRequestReview, "1")
	freshSignal := testSignal()
	freshSignal.ReceivedAt = fresh
	freshSignal.ProviderEventKey = "2"
	freshSignal.RejectionID = ID(SourcePullRequestReview, "2")
	if _, err := recorder.RecordSignal(ctx, oldSignal); err != nil {
		t.Fatalf("RecordSignal(old): %v", err)
	}
	if _, err := recorder.RecordSignal(ctx, freshSignal); err != nil {
		t.Fatalf("RecordSignal(fresh): %v", err)
	}
	oldRecord := testRecord()
	oldRecord.CreatedAt = old
	oldRecord.ID = ID(SourcePullRequestReview, "1")
	if _, err := recorder.RecordRejection(ctx, oldRecord); err != nil {
		t.Fatalf("RecordRejection(old): %v", err)
	}
	oldOutcome := Outcome{RejectionID: ID(SourcePullRequestReview, "1"), Status: OutcomeNoop, At: old}
	if _, err := recorder.RecordOutcome(ctx, oldOutcome); err != nil {
		t.Fatalf("RecordOutcome(old): %v", err)
	}
	// A foreign ConfigMap with no rejection label is never touched even if its
	// annotation happens to be old.
	if _, err := client.CoreV1().ConfigMaps(testNamespace).Create(ctx, ptrConfigMap("agentarch-delivery-x"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed foreign ConfigMap: %v", err)
	}

	deleted, err := recorder.Prune(ctx)
	if err != nil {
		t.Fatalf("Prune() unexpected error: %v", err)
	}
	if deleted != 3 {
		t.Fatalf("Prune() deleted %d, want signal+record+outcome (3)", deleted)
	}
	if _, err := recorder.GetSignal(ctx, oldSignal.EventKey()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old signal after prune = %v, want ErrNotFound", err)
	}
	if _, err := recorder.GetRejection(ctx, oldRecord.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old record after prune = %v, want ErrNotFound", err)
	}
	if _, err := recorder.GetOutcome(ctx, oldOutcome.RejectionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old outcome after prune = %v, want ErrNotFound", err)
	}
	if _, err := recorder.GetSignal(ctx, freshSignal.EventKey()); err != nil {
		t.Fatalf("fresh signal was pruned: %v", err)
	}
	if _, err := client.CoreV1().ConfigMaps(testNamespace).Get(ctx, "agentarch-delivery-x", metav1.GetOptions{}); err != nil {
		t.Fatalf("foreign ConfigMap was pruned: %v", err)
	}

	// The explicit time overrides the injected clock.
	oldOutcome2 := oldOutcome
	oldOutcome2.RejectionID = ID(SourcePullRequestReview, "3")
	if _, err := recorder.RecordOutcome(ctx, oldOutcome2); err != nil {
		t.Fatalf("RecordOutcome(old2): %v", err)
	}
	deleted, err = recorder.Prune(ctx, now.Add(time.Hour))
	if err != nil || deleted != 1 {
		t.Fatalf("Prune(now+1h) = %d, %v; want 1, nil", deleted, err)
	}
}

func TestValidationRejectsMissingFieldsAndUnknownEnums(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Signal)
	}{
		{"missing id", func(s *Signal) { s.RejectionID = "" }},
		{"missing source", func(s *Signal) { s.Source = "" }},
		{"missing event key", func(s *Signal) { s.ProviderEventKey = "" }},
		{"missing delivery", func(s *Signal) { s.DeliveryID = "" }},
		{"missing workspace", func(s *Signal) { s.Workspace = "" }},
		{"missing run", func(s *Signal) { s.RunID = "" }},
		{"missing repository", func(s *Signal) { s.Repository = "" }},
		{"missing reviewer", func(s *Signal) { s.Reviewer = "" }},
		{"missing pr", func(s *Signal) { s.PullRequest = 0 }},
		{"missing received_at", func(s *Signal) { s.ReceivedAt = time.Time{} }},
		{"bad disposition", func(s *Signal) { s.Disposition = "approved" }},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			s := testSignal()
			tt.mutate(&s)
			if err := s.Validate(); err == nil {
				t.Fatal("Signal.Validate() accepted an invalid signal")
			}
		})
	}
	recordCases := []struct {
		name   string
		mutate func(*Record)
	}{
		{"missing id", func(r *Record) { r.ID = "" }},
		{"missing workspace", func(r *Record) { r.Workspace = "" }},
		{"missing source", func(r *Record) { r.Source = "" }},
		{"missing trigger", func(r *Record) { r.Trigger = "" }},
		{"bad status", func(r *Record) { r.Status = "pending" }},
		{"missing run", func(r *Record) { r.RunID = "" }},
		{"missing created_at", func(r *Record) { r.CreatedAt = time.Time{} }},
	}
	for _, tt := range recordCases {
		t.Run("record "+tt.name, func(t *testing.T) {
			r := testRecord()
			tt.mutate(&r)
			if err := r.Validate(); err == nil {
				t.Fatal("Record.Validate() accepted an invalid record")
			}
		})
	}
	if err := (Outcome{RejectionID: "R-1", Status: "done", At: time.Now()}).Validate(); err == nil {
		t.Fatal("Outcome.Validate() accepted an unknown status")
	}
}

func TestNilClientAndMissingIdentifiers(t *testing.T) {
	recorder := K8s{Namespace: testNamespace}
	if _, err := recorder.RecordSignal(context.Background(), testSignal()); err == nil {
		t.Fatal("RecordSignal() accepted a nil client")
	}
	if _, err := recorder.RecordRejection(context.Background(), testRecord()); err == nil {
		t.Fatal("RecordRejection() accepted a nil client")
	}
	full := K8s{Client: fake.NewSimpleClientset(), Namespace: testNamespace}
	if _, err := full.GetSignal(context.Background(), " "); err == nil {
		t.Fatal("GetSignal() accepted an empty identifier")
	}
	if _, err := full.GetRejection(context.Background(), ""); err == nil {
		t.Fatal("GetRejection() accepted an empty id")
	}
	if _, err := full.GetOutcome(context.Background(), ""); err == nil {
		t.Fatal("GetOutcome() accepted an empty id")
	}
}

func TestNamesAreStableBoundedAndSeparate(t *testing.T) {
	names := []string{
		SignalName(SourcePullRequestReview, "456"),
		RecordName("R-456"),
		OutcomeName("R-456"),
		PublishName("R-456"),
		RetireName("R-456"),
	}
	seen := map[string]bool{}
	for _, name := range names {
		if len(name) > 253 || strings.ContainsAny(name, " /") {
			t.Fatalf("name %q is not a valid Kubernetes object name", name)
		}
		if seen[name] {
			t.Fatalf("duplicate name %q", name)
		}
		seen[name] = true
	}
	if SignalName(SourcePullRequestReview, "456") != SignalName(SourcePullRequestReview, "456") {
		t.Fatal("signal name is not stable")
	}
	if RecordName("R-1") == RecordName("R-2") {
		t.Fatal("two rejection ids share a record name")
	}
}

func ptrConfigMap(name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: testNamespace,
		Labels:      map[string]string{"agentarch/delivery": "webhook"},
		Annotations: map[string]string{AnnotationCreatedAt: "2020-01-01T00:00:00Z"},
	}}
}
