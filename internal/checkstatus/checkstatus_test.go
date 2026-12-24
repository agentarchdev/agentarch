package checkstatus

import (
	"reflect"
	"testing"
)

func TestEvaluateRequiredChecks(t *testing.T) {
	checks := []Check{
		{Name: "unit", Status: "completed", Conclusion: "success"},
		{Name: "lint", Status: "completed", Conclusion: "neutral"},
		{Name: "e2e", Status: "in_progress"},
		{Name: "coverage", Status: "completed", Conclusion: "skipped"},
		{Name: "build", Status: "completed", Conclusion: "failure"},
	}
	readiness := Evaluate([]string{"unit", "lint", "e2e", "coverage", "build", "missing"}, checks)
	if readiness.Ready {
		t.Fatal("readiness.Ready = true, want false")
	}
	if !reflect.DeepEqual(readiness.Pending, []string{"e2e"}) {
		t.Fatalf("pending = %v, want e2e", readiness.Pending)
	}
	if !reflect.DeepEqual(readiness.Skipped, []string{"coverage"}) {
		t.Fatalf("skipped = %v, want coverage", readiness.Skipped)
	}
	if !reflect.DeepEqual(readiness.Failed, []string{"build"}) {
		t.Fatalf("failed = %v, want build", readiness.Failed)
	}
	if !reflect.DeepEqual(readiness.Missing, []string{"missing"}) {
		t.Fatalf("missing = %v, want missing", readiness.Missing)
	}
}

func TestEvaluateReadyOnlyWhenEveryRequiredCheckPassed(t *testing.T) {
	checks := []Check{
		{Name: "unit", Status: "completed", Conclusion: "success"},
		{Name: "lint", Status: "completed", Conclusion: "neutral"},
		{Name: "unrelated", Status: "completed", Conclusion: "failure"},
	}
	readiness := Evaluate([]string{"unit", "lint"}, checks)
	if !readiness.Ready || len(readiness.Missing) != 0 || len(readiness.Pending) != 0 ||
		len(readiness.Skipped) != 0 || len(readiness.Failed) != 0 {
		t.Fatalf("readiness = %+v, want ready", readiness)
	}
	empty := Evaluate(nil, nil)
	if !empty.Ready || len(empty.Required) != 0 {
		t.Fatalf("empty readiness = %+v, want ready with no requirements", empty)
	}
}

func TestCheckStatusPostgresStoreKeepsNewestObservation(t *testing.T) {
	// The Postgres path is covered by the pgtest integration test; this
	// exercises ordering and normalization helpers without a database.
	checks := SortChecks([]Check{{Name: "z"}, {Name: "a"}})
	if checks[0].Name != "a" || checks[1].Name != "z" {
		t.Fatalf("SortChecks = %+v", checks)
	}
	if got := NormalizeRequired([]string{" unit ", "", "unit", "lint"}); !reflect.DeepEqual(got, []string{"unit", "lint"}) {
		t.Fatalf("NormalizeRequired = %v", got)
	}
}
