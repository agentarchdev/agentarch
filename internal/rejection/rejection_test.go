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
	k8stesting "k8s.io/client-go/testing"
)

const testNamespace = "control-plane"

const testReviewKey = "agentarchdev/agentarch#review-456"

func testSignal() Signal {
	return Signal{
		RejectionID:      ID(SourcePullRequestReview, testReviewKey),
		Source:           SourcePullRequestReview,
		ProviderEventKey: testReviewKey,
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
		ID:            ID(SourcePullRequestReview, testReviewKey),
		Workspace:     "agentarch",
		Source:        SourcePullRequestReview,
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
	gotByKey, err := recorder.GetSignal(ctx, signal.SignalKey())
	if err != nil {
		t.Fatalf("GetSignal(signal key) unexpected error: %v", err)
	}
	if gotByKey.RejectionID != signal.RejectionID || gotByKey.Disposition != signal.Disposition {
		t.Fatalf("GetSignal(signal key) = %+v", gotByKey)
	}
	gotByID, err := recorder.GetSignal(ctx, signal.RejectionID)
	if err != nil {
		t.Fatalf("GetSignal(rejection id) unexpected error: %v", err)
	}
	if gotByID.RejectionID != signal.RejectionID {
		t.Fatalf("GetSignal(rejection id) = %+v", gotByID)
	}
	object, err := client.CoreV1().ConfigMaps(testNamespace).
		Get(ctx, signal.ConfigMapName(), metav1.GetOptions{})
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

func TestPublishOutcomeRecordCreateGetDuplicateAndValidation(t *testing.T) {
	client := fake.NewSimpleClientset()
	recorder := K8s{Client: client, Namespace: testNamespace}
	ctx := context.Background()
	rejectionID := ID(SourcePullRequestReview, "456")
	outcome := PublishOutcome{
		RejectionID: rejectionID,
		Status:      PublishStatusPublished,
		Mode:        PublishModeCreated,
		LessonID:    "L-0123456789ABCDEF",
		Path:        "agentarch/lessons/L-0123456789ABCDEF.yaml",
		PRURL:       "https://github.com/agentarchdev/agentarch-config/pull/1",
		PRNumber:    1,
		Branch:      "agentarch/lesson-" + rejectionID,
		Message:     "published lesson in draft pull request #1",
		At:          time.Date(2026, 12, 13, 15, 3, 0, 0, time.UTC),
	}
	first, err := recorder.RecordPublishOutcome(ctx, outcome)
	if err != nil || !first {
		t.Fatalf("RecordPublishOutcome() = %v, %v; want true, nil", first, err)
	}
	second, err := recorder.RecordPublishOutcome(ctx, outcome)
	if err != nil || second {
		t.Fatalf("duplicate RecordPublishOutcome() = %v, %v; want false, nil", second, err)
	}
	got, err := recorder.GetPublishOutcome(ctx, rejectionID)
	if err != nil {
		t.Fatalf("GetPublishOutcome() unexpected error: %v", err)
	}
	if got.Status != outcome.Status || got.Mode != outcome.Mode || got.LessonID != outcome.LessonID ||
		got.Path != outcome.Path || got.PRURL != outcome.PRURL || got.PRNumber != outcome.PRNumber ||
		got.Branch != outcome.Branch || got.Message != outcome.Message || !got.At.Equal(outcome.At) {
		t.Fatalf("GetPublishOutcome() = %+v, want %+v", got, outcome)
	}
	if _, err := recorder.GetPublishOutcome(ctx, ID(SourcePullRequestReview, "999")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetPublishOutcome(missing) = %v, want ErrNotFound", err)
	}
	for name, mutate := range map[string]func(*PublishOutcome){
		"missing id":         func(p *PublishOutcome) { p.RejectionID = "" },
		"bad status":         func(p *PublishOutcome) { p.Status = "merged" },
		"missing mode":       func(p *PublishOutcome) { p.Mode = "" },
		"bad mode":           func(p *PublishOutcome) { p.Mode = "edited" },
		"missing at":         func(p *PublishOutcome) { p.At = time.Time{} },
		"negative number":    func(p *PublishOutcome) { p.PRNumber = -1 },
		"credential message": func(p *PublishOutcome) { p.Message = "token ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := outcome
			bad.RejectionID = ID(SourcePullRequestReview, name)
			mutate(&bad)
			if err := bad.Validate(); err == nil {
				t.Fatalf("PublishOutcome.Validate() accepted %s", name)
			}
		})
	}
}

func TestRetireRecordCreateGetDuplicateAndValidation(t *testing.T) {
	client := fake.NewSimpleClientset()
	recorder := K8s{Client: client, Namespace: testNamespace}
	ctx := context.Background()
	rejectionID := ID(SourcePullRequestReview, "456")
	record := RetireRecord{
		RejectionID: rejectionID,
		ReviewID:    456,
		Status:      RetireStatusRetired,
		PRURL:       "https://github.com/agentarchdev/agentarch-config/pull/1",
		Message:     "Review dismissed; lesson candidate withdrawn.",
		At:          time.Date(2026, 12, 13, 15, 4, 0, 0, time.UTC),
	}
	first, err := recorder.RecordRetire(ctx, record)
	if err != nil || !first {
		t.Fatalf("RecordRetire() = %v, %v; want true, nil", first, err)
	}
	second, err := recorder.RecordRetireOutcome(ctx, record)
	if err != nil || second {
		t.Fatalf("duplicate RecordRetireOutcome() = %v, %v; want false, nil", second, err)
	}
	got, err := recorder.GetRetire(ctx, rejectionID)
	if err != nil {
		t.Fatalf("GetRetire() unexpected error: %v", err)
	}
	if got.ReviewID != record.ReviewID || got.Status != record.Status ||
		got.PRURL != record.PRURL || got.Message != record.Message || !got.At.Equal(record.At) {
		t.Fatalf("GetRetire() = %+v, want %+v", got, record)
	}
	if _, err := recorder.GetRetire(ctx, ID(SourcePullRequestReview, "999")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRetire(missing) = %v, want ErrNotFound", err)
	}
	for name, mutate := range map[string]func(*RetireRecord){
		"missing id":         func(r *RetireRecord) { r.RejectionID = "" },
		"bad status":         func(r *RetireRecord) { r.Status = "merged" },
		"negative review id": func(r *RetireRecord) { r.ReviewID = -1 },
		"missing at":         func(r *RetireRecord) { r.At = time.Time{} },
		"credential message": func(r *RetireRecord) { r.Message = "token ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := record
			bad.RejectionID = ID(SourcePullRequestReview, name)
			mutate(&bad)
			if err := bad.Validate(); err == nil {
				t.Fatalf("RetireRecord.Validate() accepted %s", name)
			}
		})
	}
}

func TestPruneDeletesOldPublishAndRetireRecords(t *testing.T) {
	client := fake.NewSimpleClientset()
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	recorder := K8s{Client: client, Namespace: testNamespace}
	ctx := context.Background()
	old := now.Add(-Retention - time.Hour)
	rejectionID := ID(SourcePullRequestReview, "old-publish")
	if _, err := recorder.RecordPublishOutcome(ctx, PublishOutcome{
		RejectionID: rejectionID, Status: PublishStatusFailed, Message: "failed", At: old,
	}); err != nil {
		t.Fatalf("RecordPublishOutcome(old): %v", err)
	}
	if _, err := recorder.RecordRetire(ctx, RetireRecord{
		RejectionID: rejectionID, Status: RetireStatusNoCandidate, At: old,
	}); err != nil {
		t.Fatalf("RecordRetire(old): %v", err)
	}
	deleted, err := recorder.Prune(ctx, now)
	if err != nil || deleted != 2 {
		t.Fatalf("Prune() = %d, %v; want publish+retire (2), nil", deleted, err)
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
	oldSignal.ProviderEventKey = "agentarchdev/agentarch#review-1"
	oldSignal.RejectionID = ID(SourcePullRequestReview, oldSignal.ProviderEventKey)
	freshSignal := testSignal()
	freshSignal.ReceivedAt = fresh
	freshSignal.ProviderEventKey = "agentarchdev/agentarch#review-2"
	freshSignal.RejectionID = ID(SourcePullRequestReview, freshSignal.ProviderEventKey)
	if _, err := recorder.RecordSignal(ctx, oldSignal); err != nil {
		t.Fatalf("RecordSignal(old): %v", err)
	}
	if _, err := recorder.RecordSignal(ctx, freshSignal); err != nil {
		t.Fatalf("RecordSignal(fresh): %v", err)
	}
	oldRecord := testRecord()
	oldRecord.CreatedAt = old
	oldRecord.ID = ID(SourcePullRequestReview, "agentarchdev/agentarch#review-1")
	if _, err := recorder.RecordRejection(ctx, oldRecord); err != nil {
		t.Fatalf("RecordRejection(old): %v", err)
	}
	oldOutcome := Outcome{RejectionID: ID(SourcePullRequestReview, "agentarchdev/agentarch#review-1"), Status: OutcomeNoop, At: old}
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
	oldOutcome2.RejectionID = ID(SourcePullRequestReview, "agentarchdev/agentarch#review-3")
	if _, err := recorder.RecordOutcome(ctx, oldOutcome2); err != nil {
		t.Fatalf("RecordOutcome(old2): %v", err)
	}
	deleted, err = recorder.Prune(ctx, now.Add(time.Hour))
	if err != nil || deleted != 1 {
		t.Fatalf("Prune(now+1h) = %d, %v; want 1, nil", deleted, err)
	}
}

func TestSignalIdentityIsScopedByRepositoryAndAction(t *testing.T) {
	repoA := testSignal()
	repoA.Repository = "org/repo-a"
	repoA.ProviderEventKey = "org/repo-a#review-456"
	repoA.RejectionID = ID(SourcePullRequestReview, repoA.ProviderEventKey)
	repoA.PullRequestURL = "https://github.com/org/repo-a/pull/123"

	repoB := repoA
	repoB.Repository = "org/repo-b"
	repoB.ProviderEventKey = "org/repo-b#review-456"
	repoB.RejectionID = ID(SourcePullRequestReview, repoB.ProviderEventKey)
	repoB.PullRequestURL = "https://github.com/org/repo-b/pull/123"

	dismissedA := repoA
	dismissedA.Disposition = DispositionReviewDismissed
	dismissedA.DeliveryID = "delivery-dismiss"
	dismissedA.Reviewer = "bob"

	if repoA.RejectionID == repoB.RejectionID {
		t.Fatalf("two repositories share rejection id %q", repoA.RejectionID)
	}
	if repoA.ConfigMapName() == repoB.ConfigMapName() {
		t.Fatalf("two repositories share signal name %q", repoA.ConfigMapName())
	}
	if repoA.RejectionID != dismissedA.RejectionID {
		t.Fatalf("submitted and dismissed review share rejection id: %q vs %q", repoA.RejectionID, dismissedA.RejectionID)
	}
	if repoA.ConfigMapName() == dismissedA.ConfigMapName() {
		t.Fatalf("submitted and dismissed review share signal key name %q", repoA.ConfigMapName())
	}
	if SignalName(SourcePullRequestReview, repoA.ProviderEventKey, SignalActionDismissed) != dismissedA.ConfigMapName() {
		t.Fatal("SignalName with action does not match Signal.ConfigMapName")
	}

	recorder := K8s{Client: fake.NewSimpleClientset(), Namespace: testNamespace}
	ctx := context.Background()
	for _, signal := range []Signal{repoA, repoB, dismissedA} {
		if first, err := recorder.RecordSignal(ctx, signal); err != nil || !first {
			t.Fatalf("RecordSignal(%s) = %v, %v; want first", signal.SignalKey(), first, err)
		}
		got, err := recorder.GetSignal(ctx, signal.SignalKey())
		if err != nil {
			t.Fatalf("GetSignal(%s) unexpected error: %v", signal.SignalKey(), err)
		}
		if got.RejectionID != signal.RejectionID || got.Repository != signal.Repository ||
			got.Disposition != signal.Disposition {
			t.Fatalf("GetSignal(%s) = %+v, want %+v", signal.SignalKey(), got, signal)
		}
	}
	list, err := recorder.Client.CoreV1().ConfigMaps(testNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: LabelKind + "=" + LabelSignal,
	})
	if err != nil {
		t.Fatalf("list signals: %v", err)
	}
	if len(list.Items) != 3 {
		t.Fatalf("signal ConfigMaps = %d, want 3 distinct repository/action signals", len(list.Items))
	}
}

func TestSignalDuplicateWithConflictingIdentityIsAnError(t *testing.T) {
	recorder := K8s{Client: fake.NewSimpleClientset(), Namespace: testNamespace}
	ctx := context.Background()
	signal := testSignal()
	if first, err := recorder.RecordSignal(ctx, signal); err != nil || !first {
		t.Fatalf("first RecordSignal() = %v, %v; want first", first, err)
	}
	// A different delivery id/receive time for the same identity is a safe
	// duplicate, not a conflict.
	redelivered := signal
	redelivered.DeliveryID = "delivery-redelivery"
	redelivered.ReceivedAt = signal.ReceivedAt.Add(time.Minute)
	if first, err := recorder.RecordSignal(ctx, redelivered); err != nil || first {
		t.Fatalf("redelivered RecordSignal() = %v, %v; want duplicate, nil", first, err)
	}
	// Same key but different run data must not be silently accepted.
	conflict := signal
	conflict.RunID = "22222222-2222-4222-8222-222222222222"
	if _, err := recorder.RecordSignal(ctx, conflict); err == nil || !strings.Contains(err.Error(), "different") {
		t.Fatalf("RecordSignal(conflict) = %v, want a conflict error", err)
	}
	got, err := recorder.GetSignal(ctx, signal.SignalKey())
	if err != nil || got.RunID != signal.RunID {
		t.Fatalf("stored signal after conflict = %+v, %v; want original", got, err)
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
		{"bad source", func(s *Signal) { s.Source = "issues" }},
		{"mismatched rejection id", func(s *Signal) { s.RejectionID = ID(SourcePullRequestReview, "other") }},
		{"credential in reviewer", func(s *Signal) { s.Reviewer = "ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" }},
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
		{"bad source", func(r *Record) { r.Source = "issues" }},
		{"bad trigger", func(r *Record) { r.Trigger = "opened" }},
		{"credential in reason", func(r *Record) { r.Reason = "token ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" }},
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
	outcomeCases := []struct {
		name   string
		mutate func(*Outcome)
	}{
		{"credential candidate", func(o *Outcome) {
			o.Candidate = map[string]any{"text": "use ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
		}},
		{"oversized candidate", func(o *Outcome) {
			o.Candidate = map[string]any{"text": strings.Repeat("x", MaxCandidateJSONBytes)}
		}},
		{"non-json candidate", func(o *Outcome) { o.Candidate = map[string]any{"chan": make(chan int)} }},
		{"credential finding", func(o *Outcome) { o.Findings = []string{"Bearer abcdefghijklmnopqrstuvwxyz0123456789"} }},
	}
	for _, tt := range outcomeCases {
		t.Run("outcome "+tt.name, func(t *testing.T) {
			outcome := Outcome{RejectionID: "R-1", Status: OutcomeCandidate, At: time.Now()}
			tt.mutate(&outcome)
			if err := outcome.Validate(); err == nil {
				t.Fatal("Outcome.Validate() accepted an invalid outcome")
			}
		})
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
	if _, err := recorder.RecordPublishOutcome(context.Background(), PublishOutcome{
		RejectionID: "R-1", Status: PublishStatusFailed, At: time.Now(),
	}); err == nil {
		t.Fatal("RecordPublishOutcome() accepted a nil client")
	}
	if _, err := recorder.RecordRetire(context.Background(), RetireRecord{
		RejectionID: "R-1", Status: RetireStatusFailed, At: time.Now(),
	}); err == nil {
		t.Fatal("RecordRetire() accepted a nil client")
	}
	if _, err := full.GetPublishOutcome(context.Background(), ""); err == nil {
		t.Fatal("GetPublishOutcome() accepted an empty id")
	}
	if _, err := full.GetRetire(context.Background(), ""); err == nil {
		t.Fatal("GetRetire() accepted an empty id")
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

func TestActionScopedSignalMissDoesNotList(t *testing.T) {
	client := fake.NewSimpleClientset()
	recorder := K8s{Client: client, Namespace: testNamespace}
	ctx := context.Background()
	signal := testSignal()
	key := SignalKey(signal.EventKey(), SignalActionDismissed)
	if _, err := recorder.GetSignal(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSignal(action key) = %v, want ErrNotFound", err)
	}
	if got := listActionCount(client.Actions()); got != 0 {
		t.Fatalf("action-scoped miss listed signals %d times, want 0", got)
	}
	if _, err := recorder.GetSignal(ctx, SignalPrefix+"missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSignal(explicit object) = %v, want ErrNotFound", err)
	}
	if got := listActionCount(client.Actions()); got != 0 {
		t.Fatalf("explicit object miss listed signals %d times, want 0", got)
	}
	// A rejection id can name more than one action-scoped signal, so its miss
	// still uses the label-scoped list.
	if _, err := recorder.GetSignal(ctx, signal.RejectionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSignal(rejection id) = %v, want ErrNotFound", err)
	}
	if got := listActionCount(client.Actions()); got != 1 {
		t.Fatalf("rejection-id miss listed signals %d times, want 1", got)
	}
}

func listActionCount(actions []k8stesting.Action) int {
	lists := 0
	for _, action := range actions {
		if action.GetVerb() == "list" && action.GetResource().Resource == "configmaps" {
			lists++
		}
	}
	return lists
}

func TestMergedOutcomeSignalUsesItsOwnSourceActionAndDisposition(t *testing.T) {
	signal := testSignal()
	signal.Source = SourcePullRequestMerged
	signal.ProviderEventKey = "agentarchdev/agentarch#pr-123"
	signal.RejectionID = ID(signal.Source, signal.ProviderEventKey)
	signal.Disposition = DispositionPRMerged
	signal.Reason = "Capture one reusable lesson from the merged change."
	if err := signal.Validate(); err != nil {
		t.Fatalf("merged outcome signal Validate() = %v", err)
	}
	if signal.Action() != SignalActionMerged ||
		ActionForDisposition(DispositionPRMerged) != SignalActionMerged {
		t.Fatalf("merged action = %q, want %q", signal.Action(), SignalActionMerged)
	}
	recorder := K8s{Client: fake.NewSimpleClientset(), Namespace: testNamespace}
	ctx := context.Background()
	if _, err := recorder.RecordSignal(ctx, signal); err != nil {
		t.Fatalf("RecordSignal(merged) = %v", err)
	}
	got, err := recorder.GetSignalForAction(ctx, signal.EventKey(), SignalActionMerged)
	if err != nil || got.RejectionID != signal.RejectionID || got.Disposition != DispositionPRMerged {
		t.Fatalf("GetSignalForAction(merged) = %+v, %v", got, err)
	}
}

func TestRevertAndProductionSignalsUseOwnSourcesActionsAndDispositions(t *testing.T) {
	cases := []struct {
		source      string
		trigger     string
		disposition string
		action      string
		key         string
	}{
		{SourceRevert, TriggerPRReverted, DispositionPRReverted, SignalActionReverted, "agentarchdev/agentarch#revert-pr-9"},
		{SourceProduction, TriggerProductionFailed, DispositionProductionFailed, SignalActionReported, "agentarchdev/agentarch#run-1#incident-a"},
	}
	for _, tc := range cases {
		signal := testSignal()
		signal.Source = tc.source
		signal.ProviderEventKey = tc.key
		signal.RejectionID = ID(tc.source, tc.key)
		signal.Disposition = tc.disposition
		signal.Reason = "Production checkout failed after the merged change."
		if err := signal.Validate(); err != nil {
			t.Fatalf("%s signal Validate() = %v", tc.source, err)
		}
		if signal.Action() != tc.action || ActionForDisposition(tc.disposition) != tc.action {
			t.Fatalf("%s action = %q, want %q", tc.source, signal.Action(), tc.action)
		}
		record := testRecord()
		record.Source = tc.source
		record.Trigger = tc.trigger
		if err := record.Validate(); err != nil {
			t.Fatalf("%s record Validate() = %v", tc.source, err)
		}
		recorder := K8s{Client: fake.NewSimpleClientset(), Namespace: testNamespace}
		ctx := context.Background()
		if _, err := recorder.RecordSignal(ctx, signal); err != nil {
			t.Fatalf("%s RecordSignal() = %v", tc.source, err)
		}
		got, err := recorder.GetSignalForAction(ctx, signal.EventKey(), tc.action)
		if err != nil || got.RejectionID != signal.RejectionID || got.Disposition != tc.disposition {
			t.Fatalf("%s GetSignalForAction() = %+v, %v", tc.source, got, err)
		}
	}
}

func TestStaleAndSubmittedSignalsUseSeparateActionKeys(t *testing.T) {
	submitted := testSignal()
	stale := submitted
	stale.Disposition = DispositionStale
	stale.DeliveryID = "delivery-stale"
	stale.ReceivedAt = submitted.ReceivedAt.Add(time.Minute)

	if ActionForDisposition(DispositionStale) != SignalActionStale {
		t.Fatalf("ActionForDisposition(stale) = %q, want %q",
			ActionForDisposition(DispositionStale), SignalActionStale)
	}
	if submitted.SignalKey() == stale.SignalKey() {
		t.Fatalf("stale and submitted share signal key %q", submitted.SignalKey())
	}
	if submitted.ConfigMapName() == stale.ConfigMapName() {
		t.Fatalf("stale and submitted share ConfigMap name %q", submitted.ConfigMapName())
	}
	if submitted.RejectionID != stale.RejectionID {
		t.Fatalf("stale and submitted changed rejection id: %q vs %q", submitted.RejectionID, stale.RejectionID)
	}
	recorder := K8s{Client: fake.NewSimpleClientset(), Namespace: testNamespace}
	ctx := context.Background()
	if first, err := recorder.RecordSignal(ctx, submitted); err != nil || !first {
		t.Fatalf("RecordSignal(submitted) = %v, %v; want first", first, err)
	}
	if first, err := recorder.RecordSignal(ctx, stale); err != nil || !first {
		t.Fatalf("RecordSignal(stale after submitted) = %v, %v; want first, no conflict", first, err)
	}
	// Replaying either action is a duplicate, not a conflict.
	if first, err := recorder.RecordSignal(ctx, stale); err != nil || first {
		t.Fatalf("RecordSignal(stale replay) = %v, %v; want duplicate, nil", first, err)
	}
	if first, err := recorder.RecordSignal(ctx, submitted); err != nil || first {
		t.Fatalf("RecordSignal(submitted replay) = %v, %v; want duplicate, nil", first, err)
	}
	got, err := recorder.GetSignalForAction(ctx, stale.EventKey(), SignalActionStale)
	if err != nil || got.Disposition != DispositionStale {
		t.Fatalf("GetSignalForAction(stale) = %+v, %v", got, err)
	}
	got, err = recorder.GetSignalForAction(ctx, submitted.EventKey(), SignalActionSubmitted)
	if err != nil || got.Disposition != DispositionReviewChangesRequested {
		t.Fatalf("GetSignalForAction(submitted) = %+v, %v", got, err)
	}
}

func TestGetSignalForActionRequestsTheDismissalSignalExplicitly(t *testing.T) {
	submitted := testSignal()
	dismissed := submitted
	dismissed.Disposition = DispositionReviewDismissed
	dismissed.DeliveryID = "delivery-dismissed"
	dismissed.Reviewer = "bob"
	// A later submitted signal is the most recent for the shared rejection id;
	// a lookup by rejection id would return it, so retirement must ask for the
	// dismissal action explicitly.
	dismissed.ReceivedAt = submitted.ReceivedAt.Add(-time.Minute)
	submitted.ReceivedAt = submitted.ReceivedAt.Add(time.Minute)

	recorder := K8s{Client: fake.NewSimpleClientset(), Namespace: testNamespace}
	ctx := context.Background()
	for _, signal := range []Signal{submitted, dismissed} {
		if first, err := recorder.RecordSignal(ctx, signal); err != nil || !first {
			t.Fatalf("RecordSignal(%s) = %v, %v; want first", signal.Action(), first, err)
		}
	}
	latest, err := recorder.GetSignal(ctx, submitted.RejectionID)
	if err != nil || latest.Disposition != DispositionReviewChangesRequested {
		t.Fatalf("GetSignal(rejection id) = %+v, %v; want most recent submitted", latest, err)
	}
	explicit, err := recorder.GetSignalForAction(ctx, submitted.EventKey(), SignalActionDismissed)
	if err != nil {
		t.Fatalf("GetSignalForAction(dismissed) error: %v", err)
	}
	if explicit.Disposition != DispositionReviewDismissed || explicit.Reviewer != "bob" ||
		explicit.SignalKey() != SignalKey(submitted.EventKey(), SignalActionDismissed) {
		t.Fatalf("GetSignalForAction(dismissed) = %+v, want the dismissal signal", explicit)
	}
	if _, err := recorder.GetSignalForAction(ctx, submitted.EventKey(), SignalActionClosed); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSignalForAction(closed) = %v, want ErrNotFound", err)
	}
}

func TestConservativeLessonStatusesValidate(t *testing.T) {
	for _, status := range []string{
		StatusReasonUnavailable,
		StatusPinnedConfigMissing,
		StatusEvidenceUnavailable,
	} {
		record := testRecord()
		record.Status = status
		record.Reason = ""
		record.ReasonPresent = false
		if err := record.Validate(); err != nil {
			t.Fatalf("Record.Validate() rejected status %q: %v", status, err)
		}
	}
}

func ptrConfigMap(name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: testNamespace,
		Labels:      map[string]string{"agentarch/delivery": "webhook"},
		Annotations: map[string]string{AnnotationCreatedAt: "2020-01-01T00:00:00Z"},
	}}
}
