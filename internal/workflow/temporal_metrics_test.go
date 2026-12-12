package workflow

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/bolacha/agento/internal/metrics"
)

func TestMetricsHandlerPublishesPlatformNames(t *testing.T) {
	m := metrics.New()
	handler := NewMetricsHandler(m).
		WithTags(map[string]string{"workflow_type": "RunWorkflow"}).
		WithTags(map[string]string{"status": "succeeded", "result": "ready"})

	handler.Counter(metrics.TerminalCounterName).Inc(1)
	handler.Counter(metrics.StartupCounterName).Inc(1)
	handler.Counter(metrics.BudgetCounterName).Inc(1)
	handler.Timer(metrics.RunDurationName).Record(90 * time.Second)

	want := `
# HELP agento_run_terminal_total Runs that reached a terminal status.
# TYPE agento_run_terminal_total counter
agento_run_terminal_total{status="succeeded"} 1
# HELP agento_run_startup_total Run startup outcomes.
# TYPE agento_run_startup_total counter
agento_run_startup_total{result="ready"} 1
# HELP agento_budget_classification_total Budget classifications by result.
# TYPE agento_budget_classification_total counter
agento_budget_classification_total{result="ready"} 1
`
	if err := testutil.GatherAndCompare(m.Gatherer(), strings.NewReader(want),
		"agento_run_terminal_total", "agento_run_startup_total",
		"agento_budget_classification_total"); err != nil {
		t.Fatal(err)
	}
	if got := histogramSamples(t, m, metrics.RunDurationName); got != 1 {
		t.Fatalf("duration observations = %d, want 1", got)
	}
}

func TestMetricsHandlerIgnoresSdkMetrics(t *testing.T) {
	// The SDK sends its own workflow, activity, and gRPC series through the
	// same handler. The platform publishes only its names, so a scrape never
	// inherits a cardinality surprise from an SDK upgrade.
	m := metrics.New()
	handler := NewMetricsHandler(m)

	handler.Counter("temporal_workflow_completed").Inc(1)
	handler.Gauge("temporal_sticky_cache_size").Update(3)
	handler.Timer("temporal_workflow_endtoend_latency").Record(time.Second)

	families, err := m.Gatherer().Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, family := range families {
		if strings.HasPrefix(family.GetName(), "temporal_") {
			t.Fatalf("SDK metric %q leaked into the registry", family.GetName())
		}
	}
}
