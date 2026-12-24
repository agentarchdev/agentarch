package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestNilMetricsIsUsable(t *testing.T) {
	var m *Metrics
	m.HTTPRequest("getRun", "GET", 200, time.Millisecond)
	m.CreateOutcome("created", time.Millisecond)
	m.RunTerminalCount("succeeded")
	m.RunTerminalDuration("succeeded", time.Second)
	m.RunStartup("ready")
	m.RunSpend(0.01)
	m.KeyRevoke("revoked", time.Millisecond)
	m.BoardHandoff("handed_off")
	m.TemporalQuery("ok")
	m.BudgetClassification("budget_exhausted")
	m.SandboxCreate(time.Second)
	m.SetWorkerUp(true)
	m.SetFactoryReport("7d", map[string]float64{"runs_total": 1})
	m.RunQueue(3, time.Minute)
	m.RunQueueWait(time.Minute)
	m.CardReconcile("stale", 10*time.Minute)
}

func TestLabelNamesAreBounded(t *testing.T) {
	// Every label is an enumerated kind, never an identity. A new label, such
	// as run_id or workspace, breaks this test on purpose: it is a cardinality
	// decision, not an implementation detail.
	m := New()
	m.HTTPRequest("getRun", "GET", 200, time.Second)
	m.CreateOutcome("created", time.Second)
	m.RunTerminalCount("succeeded")
	m.RunTerminalDuration("succeeded", time.Second)
	m.RunStartup("ready")
	m.RunSpend(0.01)
	m.KeyRevoke("revoked", time.Second)
	m.BoardHandoff("handed_off")
	m.TemporalQuery("ok")
	m.BudgetClassification("budget_exhausted")
	m.SandboxCreate(time.Second)
	m.SetWorkerUp(true)
	m.SetFactoryReport("7d", map[string]float64{"runs_total": 1})
	m.RunQueue(3, time.Minute)
	m.RunQueueWait(time.Minute)
	m.CardReconcile("stale", 10*time.Minute)

	families, err := m.registry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}

	allowed := map[string][]string{
		"agentarch_http_requests_total":             {"method", "route", "status"},
		"agentarch_http_request_duration_seconds":   {"method", "route", "status"},
		"agentarch_run_creates_total":               {"outcome"},
		"agentarch_run_create_duration_seconds":     {"outcome"},
		"agentarch_run_terminal_total":              {"status"},
		"agentarch_run_duration_seconds":            {"status"},
		"agentarch_run_startup_total":               {"result"},
		"agentarch_run_spend_usd":                   nil,
		"agentarch_key_revoke_total":                {"result"},
		"agentarch_key_revoke_duration_seconds":     {"result"},
		"agentarch_board_handoff_total":             {"result"},
		"agentarch_temporal_query_total":            {"result"},
		"agentarch_budget_classification_total":     {"result"},
		"agentarch_sandbox_create_duration_seconds": nil,
		"agentarch_worker_up":                       nil,
		"agentarch_factory_report_value":            {"metric", "window"},
		"agentarch_run_queue_depth":                 nil,
		"agentarch_run_queue_oldest_age_seconds":    nil,
		"agentarch_run_queue_wait_seconds":          nil,
		"agentarch_card_reconcile_total":            {"result"},
		"agentarch_card_reconcile_age_seconds":      nil,
	}

	seen := make(map[string]bool, len(families))
	for _, f := range families {
		name := f.GetName()
		seen[name] = true
		want, ok := allowed[name]
		if !ok {
			t.Errorf("unexpected metric family %q", name)
			continue
		}
		var got []string
		if metric := f.GetMetric(); len(metric) > 0 {
			for _, l := range metric[0].GetLabel() {
				got = append(got, l.GetName())
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s labels = %v, want %v", name, got, want)
		}
	}
	for name := range allowed {
		if !seen[name] {
			t.Errorf("metric family %q was not gathered", name)
		}
	}
}

func TestHTTPRequestUsesStatusText(t *testing.T) {
	m := New()
	m.HTTPRequest("createRun", "POST", 201, 10*time.Millisecond)

	want := `
# HELP agentarch_http_requests_total HTTP requests by route, method, and status.
# TYPE agentarch_http_requests_total counter
agentarch_http_requests_total{method="POST",route="createRun",status="Created"} 1
`
	if err := testutil.CollectAndCompare(m.httpRequests, strings.NewReader(want)); err != nil {
		t.Fatal(err)
	}
}

func TestHandlerServesTextFormat(t *testing.T) {
	m := New()
	m.SetWorkerUp(true)

	srv := httptest.NewServer(m.Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("get metrics: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !strings.Contains(string(body), "agentarch_worker_up 1") {
		t.Fatalf("body does not report the worker gauge:\n%s", body)
	}
}

func TestWorkerUpToggles(t *testing.T) {
	m := New()
	m.SetWorkerUp(true)
	if got := testutil.ToFloat64(m.workerUp); got != 1 {
		t.Fatalf("worker up = %v, want 1", got)
	}
	m.SetWorkerUp(false)
	if got := testutil.ToFloat64(m.workerUp); got != 0 {
		t.Fatalf("worker up = %v, want 0", got)
	}
}
