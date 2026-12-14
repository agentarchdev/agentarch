package runmeta

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

const testNamespace = "control-plane"

func validRecord(runID string, created time.Time) Record {
	return Record{
		RunID:         runID,
		Workspace:     "ws-a",
		Repository:    "agentarchdev/agentarch",
		Agent:         "implementation",
		Model:         "deepseek-chat",
		Stage:         "development",
		Role:          "writer",
		ClaimID:       "card-ws-a-1-PVTI_1",
		Attempt:       2,
		Parent:        "card-ws-a-1-PVTI_1",
		CardProvider:  "github",
		CardProject:   "7",
		CardItem:      "PVTI_1",
		CardURL:       "https://github.com/agentarchdev/agentarch/issues/1",
		ConfigVersion: "v1",
		BudgetUSD:     2.5,
		PlanSummary:   "ship the loader test",
		TaskTitles:    []string{"Add the test", "Run verify"},
		BriefDigest:   "0123456789abcdef",
		TurnReason:    "one change, one reviewer",
		CreatedAt:     created,
	}
}

func TestRecordThenGetRoundTrips(t *testing.T) {
	client := fake.NewSimpleClientset()
	recorder := K8s{Client: client, Namespace: testNamespace}
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	record := validRecord("run-1", now)
	ctx := context.Background()
	first, err := recorder.Record(ctx, record)
	if err != nil {
		t.Fatalf("Record() unexpected error: %v", err)
	}
	if !first {
		t.Fatal("Record() reported a duplicate for a new run")
	}
	got, err := recorder.Get(ctx, "run-1")
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	if got.RunID != record.RunID || got.Workspace != record.Workspace ||
		got.Repository != record.Repository || got.Agent != record.Agent ||
		got.Model != record.Model || got.Stage != record.Stage || got.Role != record.Role ||
		got.ClaimID != record.ClaimID || got.Attempt != record.Attempt ||
		got.Parent != record.Parent || got.CardProvider != record.CardProvider ||
		got.CardProject != record.CardProject || got.CardItem != record.CardItem ||
		got.CardURL != record.CardURL || got.ConfigVersion != record.ConfigVersion ||
		got.BudgetUSD != record.BudgetUSD || got.PlanSummary != record.PlanSummary ||
		len(got.TaskTitles) != 2 || got.BriefDigest != record.BriefDigest ||
		got.TurnReason != record.TurnReason || !got.CreatedAt.Equal(now) {
		t.Fatalf("Get() = %+v, want %+v", got, record)
	}
	object, err := client.CoreV1().ConfigMaps(testNamespace).
		Get(ctx, Name("run-1"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read ConfigMap: %v", err)
	}
	if object.Labels[LabelKind] != LabelKindValue {
		t.Fatalf("label %s = %q, want %q", LabelKind, object.Labels[LabelKind], LabelKindValue)
	}
	if object.Annotations[AnnotationID] != "run-1" {
		t.Fatalf("annotation %s = %q, want run-1", AnnotationID, object.Annotations[AnnotationID])
	}
	if object.Annotations[AnnotationCreatedAt] != "2026-12-13T15:00:00Z" {
		t.Fatalf("created-at annotation = %q", object.Annotations[AnnotationCreatedAt])
	}
	// The persisted JSON carries no member that could hold a credential or a
	// checkout, and the card body never enters this record.
	var shape map[string]any
	if err := json.Unmarshal([]byte(object.Data[DataRecord]), &shape); err != nil {
		t.Fatalf("decode stored record: %v", err)
	}
	for _, forbidden := range []string{"key", "token", "checkout", "card_body", "log"} {
		if _, ok := shape[forbidden]; ok {
			t.Fatalf("stored record carries forbidden field %q", forbidden)
		}
	}
}

func TestRecordDuplicateIsNotAnError(t *testing.T) {
	client := fake.NewSimpleClientset()
	recorder := K8s{Client: client, Namespace: testNamespace}
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	ctx := context.Background()
	if first, err := recorder.Record(ctx, validRecord("run-1", now)); err != nil || !first {
		t.Fatalf("first Record() = %v, %v; want true, nil", first, err)
	}
	second, err := recorder.Record(ctx, validRecord("run-1", now.Add(time.Hour)))
	if err != nil {
		t.Fatalf("second Record() unexpected error: %v", err)
	}
	if second {
		t.Fatal("second Record() reported first; want duplicate")
	}
	got, err := recorder.Get(ctx, "run-1")
	if err != nil {
		t.Fatalf("Get() unexpected error: %v", err)
	}
	if !got.CreatedAt.Equal(now) {
		t.Fatalf("duplicate overwrote created_at = %v, want %v", got.CreatedAt, now)
	}
}

func TestGetMissingIsNotFound(t *testing.T) {
	recorder := K8s{Client: fake.NewSimpleClientset(), Namespace: testNamespace}
	if _, err := recorder.Get(context.Background(), "run-missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() error = %v, want ErrNotFound", err)
	}
}

func TestRecordValidatesAndBounds(t *testing.T) {
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		mutate func(*Record)
		want   string
	}{
		{name: "missing run id", mutate: func(r *Record) { r.RunID = " " }, want: "run_id"},
		{name: "missing workspace", mutate: func(r *Record) { r.Workspace = "" }, want: "workspace"},
		{name: "control char", mutate: func(r *Record) { r.Agent = "a\nb" }, want: "agent"},
		{name: "negative attempt", mutate: func(r *Record) { r.Attempt = -1 }, want: "attempt"},
		{name: "negative budget", mutate: func(r *Record) { r.BudgetUSD = -1 }, want: "budget_usd"},
		{name: "missing created_at", mutate: func(r *Record) { r.CreatedAt = time.Time{} }, want: "created_at"},
		{name: "plan summary too long", mutate: func(r *Record) { r.PlanSummary = strings.Repeat("x", MaxPlanSummaryChars+1) }, want: "plan_summary"},
		{name: "turn reason too long", mutate: func(r *Record) { r.TurnReason = strings.Repeat("x", MaxTurnReasonChars+1) }, want: "turn_reason"},
		{name: "brief digest too long", mutate: func(r *Record) { r.BriefDigest = strings.Repeat("x", MaxBriefDigestChars+1) }, want: "brief_digest"},
		{name: "too many titles", mutate: func(r *Record) {
			r.TaskTitles = make([]string, MaxTaskTitles+1)
		}, want: "task_titles"},
		{name: "title too long", mutate: func(r *Record) {
			r.TaskTitles = []string{strings.Repeat("x", MaxTaskTitleChars+1)}
		}, want: "task_titles[0]"},
		{name: "plan summary credential", mutate: func(r *Record) {
			r.PlanSummary = "use token ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		}, want: "plan_summary"},
		{name: "turn reason credential", mutate: func(r *Record) {
			r.TurnReason = "Authorization: Bearer abcdefghijklmnopqrstuvwxyz0123456789"
		}, want: "turn_reason"},
		{name: "task title credential", mutate: func(r *Record) {
			r.TaskTitles = []string{"rotate sk-aaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
		}, want: "task_titles[0]"},
		{name: "card url userinfo", mutate: func(r *Record) {
			r.CardURL = "https://user:secret@github.com/agentarchdev/agentarch/issues/1"
		}, want: "card_url"},
		{name: "card url token", mutate: func(r *Record) { r.CardURL = "https://ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa@github.com/x" }, want: "card_url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			record := validRecord("run-1", now)
			tt.mutate(&record)
			err := record.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() error = %v, want one naming %q", err, tt.want)
			}
			recorder := K8s{Client: fake.NewSimpleClientset(), Namespace: testNamespace}
			if _, err := recorder.Record(context.Background(), record); err == nil {
				t.Fatal("Record() accepted an invalid record")
			}
		})
	}
}

func TestUnicodePlanContextFitsTheRuneBound(t *testing.T) {
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	record := validRecord("run-1", now)
	record.PlanSummary = strings.Repeat("é", MaxPlanSummaryChars)
	record.TurnReason = strings.Repeat("ü", MaxTurnReasonChars)
	record.TaskTitles = []string{strings.Repeat("界", MaxTaskTitleChars)}
	if err := record.Validate(); err != nil {
		t.Fatalf("Validate() rejected a value at the rune cap: %v", err)
	}
	if utf8.RuneCountInString(record.PlanSummary) != MaxPlanSummaryChars {
		t.Fatal("fixture is not at the rune cap")
	}
}

func TestPruneDeletesOnlyOldRecords(t *testing.T) {
	client := fake.NewSimpleClientset()
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	recorder := K8s{Client: client, Namespace: testNamespace, Now: func() time.Time { return now }}
	ctx := context.Background()
	old := now.Add(-Retention - time.Hour)
	fresh := now.Add(-Retention + time.Hour)
	if _, err := recorder.Record(ctx, validRecord("run-old", old)); err != nil {
		t.Fatalf("Record(old): %v", err)
	}
	if _, err := recorder.Record(ctx, validRecord("run-fresh", fresh)); err != nil {
		t.Fatalf("Record(fresh): %v", err)
	}
	deleted, err := recorder.Prune(ctx)
	if err != nil {
		t.Fatalf("Prune() unexpected error: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("Prune() deleted %d, want 1", deleted)
	}
	if _, err := recorder.Get(ctx, "run-old"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old record error = %v, want ErrNotFound", err)
	}
	if _, err := recorder.Get(ctx, "run-fresh"); err != nil {
		t.Fatalf("fresh record was pruned: %v", err)
	}

	// An explicit time overrides the injected clock.
	if _, err := recorder.Record(ctx, validRecord("run-old-2", old)); err != nil {
		t.Fatalf("Record(old-2): %v", err)
	}
	deleted, err = recorder.Prune(ctx, now.Add(time.Hour))
	if err != nil || deleted != 1 {
		t.Fatalf("Prune(now+1h) = %d, %v; want 1, nil", deleted, err)
	}
}

func TestPruneIgnoresOtherConfigMaps(t *testing.T) {
	client := fake.NewSimpleClientset(corev1ConfigMap("agentarch-delivery-abc", map[string]string{"agentarch/delivery": "webhook"}, oldAnnotation()))
	recorder := K8s{Client: client, Namespace: testNamespace}
	deleted, err := recorder.Prune(context.Background(), time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC))
	if err != nil || deleted != 0 {
		t.Fatalf("Prune() = %d, %v; want 0, nil", deleted, err)
	}
}

func TestNameIsStableAndSeparate(t *testing.T) {
	if Name("a") != Name("a") {
		t.Fatal("Name is not stable")
	}
	if Name("a") == Name("b") {
		t.Fatal("two run ids share a name")
	}
	if !strings.HasPrefix(Name("a"), ObjectPrefix) || len(Name("a")) > 253 {
		t.Fatalf("Name = %q, want prefix %q and a valid Kubernetes name", Name("a"), ObjectPrefix)
	}
}

func TestRecordRefusesNilClientAndEmptyID(t *testing.T) {
	recorder := K8s{Namespace: testNamespace}
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	if _, err := recorder.Record(context.Background(), validRecord("run-1", now)); err == nil {
		t.Fatal("Record() accepted a nil client")
	}
	if _, err := recorder.Get(context.Background(), "run-1"); err == nil {
		t.Fatal("Get() accepted a nil client")
	}
	if _, err := (K8s{Client: fake.NewSimpleClientset(), Namespace: testNamespace}).Get(context.Background(), " "); err == nil {
		t.Fatal("Get() accepted an empty run id")
	}
}

func corev1ConfigMap(name string, labels map[string]string, annotations map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: testNamespace, Labels: labels, Annotations: annotations,
	}}
}

func oldAnnotation() map[string]string {
	return map[string]string{AnnotationCreatedAt: "2020-01-01T00:00:00Z"}
}
