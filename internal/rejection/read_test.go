package rejection

import (
	"context"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"
)

func TestListRejectionsAndLifecycleReads(t *testing.T) {
	client := fake.NewSimpleClientset()
	store := K8s{Client: client, Namespace: testNamespace}
	ctx := context.Background()
	record := testRecord()
	if ok, err := store.RecordRejection(ctx, record); err != nil || !ok {
		t.Fatalf("RecordRejection() = %v, %v", ok, err)
	}
	second := testRecord()
	second.ID = ID(SourcePullRequest, "999")
	second.Source = SourcePullRequest
	second.Status = StatusReasonless
	second.Workspace = "other"
	second.CreatedAt = record.CreatedAt.Add(time.Minute)
	if ok, err := store.RecordRejection(ctx, second); err != nil || !ok {
		t.Fatalf("RecordRejection(second) = %v, %v", ok, err)
	}
	outcome := Outcome{
		RejectionID: record.ID, Status: OutcomeCandidate,
		Candidate: map[string]any{"text": "Add the unknown-key test."},
		Model:     "deepseek-flash", KeyRevoked: true, SpendKnown: true, SpendUSD: 0.01,
		At: record.CreatedAt.Add(time.Minute),
	}
	if ok, err := store.RecordOutcome(ctx, outcome); err != nil || !ok {
		t.Fatalf("RecordOutcome() = %v, %v", ok, err)
	}
	publish := PublishOutcome{
		RejectionID: record.ID, Status: PublishStatusPublished, Mode: PublishModeCreated,
		LessonID: "L-0123456789ABCDEF", PRURL: "https://github.com/agentarchdev/agentarch-config/pull/1",
		PRNumber: 1, At: record.CreatedAt.Add(2 * time.Minute),
	}
	if ok, err := store.RecordPublishOutcome(ctx, publish); err != nil || !ok {
		t.Fatalf("RecordPublishOutcome() = %v, %v", ok, err)
	}

	list, err := store.List(ctx, ListFilter{})
	if err != nil {
		t.Fatalf("List() error: %v", err)
	}
	if len(list) != 2 || list[0].ID != second.ID || list[1].ID != record.ID {
		t.Fatalf("List() = %+v, want newest first", list)
	}
	filtered, err := store.List(ctx, ListFilter{Workspace: "agentarch", Status: StatusRecorded, Limit: 1})
	if err != nil || len(filtered) != 1 || filtered[0].ID != record.ID {
		t.Fatalf("List(filtered) = %+v err=%v", filtered, err)
	}
	since, err := store.List(ctx, ListFilter{Since: record.CreatedAt.Add(30 * time.Second)})
	if err != nil || len(since) != 1 || since[0].ID != second.ID {
		t.Fatalf("List(since) = %+v err=%v", since, err)
	}

	lifecycle, err := store.ListLifecycle(ctx, ListFilter{Workspace: "agentarch"})
	if err != nil {
		t.Fatalf("ListLifecycle() error: %v", err)
	}
	if len(lifecycle) != 1 || lifecycle[0].Record.ID != record.ID || lifecycle[0].Outcome == nil ||
		lifecycle[0].Outcome.Status != OutcomeCandidate || lifecycle[0].Publish == nil ||
		lifecycle[0].Publish.LessonID != "L-0123456789ABCDEF" || lifecycle[0].Retire != nil {
		t.Fatalf("ListLifecycle() = %+v", lifecycle)
	}
	if _, err := (K8s{}).List(ctx, ListFilter{}); err == nil {
		t.Fatal("List() without a client succeeded")
	}
}
