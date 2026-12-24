package httpapi_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/factoryreport"
	"github.com/agentarchdev/agentarch/internal/httpapi"
)

type fakeFactoryReporter struct {
	query  factoryreport.Query
	report factoryreport.Report
	err    error
	calls  int
}

func (f *fakeFactoryReporter) Report(_ context.Context, q factoryreport.Query) (factoryreport.Report, error) {
	f.calls++
	f.query = q
	if f.err != nil {
		return factoryreport.Report{}, f.err
	}
	return f.report, nil
}

func TestFactoryReportRouteAuthValidationAndResponse(t *testing.T) {
	reporter := &fakeFactoryReporter{
		report: factoryreport.Report{
			Workspace: "ws-1",
			Runs: factoryreport.RunSummary{
				Total:                     4,
				CodingFirstTryTotal:       2,
				CodingFirstTrySucceeded:   1,
				CodingFirstTrySuccessRate: 0.5,
			},
			Verification: factoryreport.VerificationSummary{Total: 2, Passed: 2, PassRate: 1},
		},
	}
	h := newHarnessWithDeps(t, func(d *httpapi.Deps) { d.FactoryReports = reporter })

	if rec := h.do(t, "GET", "/v1/reports/factory", "", "", ""); rec.Code != 401 {
		t.Fatalf("missing bearer status = %d, want 401", rec.Code)
	}
	if rec := h.do(t, "GET", "/v1/reports/factory", "bogus", "", ""); rec.Code != 401 {
		t.Fatalf("invalid bearer status = %d, want 401", rec.Code)
	}

	invalid := []string{
		"/v1/reports/factory?since=not-a-time",
		"/v1/reports/factory?until=2026-04-01",
		"/v1/reports/factory?since=2026-04-02T00:00:00Z&until=2026-04-01T00:00:00Z",
		"/v1/reports/factory?workspace=" + strings.Repeat("a", 129),
	}
	for _, path := range invalid {
		rec := h.do(t, "GET", path, userToken, "", "")
		if rec.Code != 400 {
			t.Fatalf("%s status = %d, want 400: %s", path, rec.Code, rec.Body.String())
		}
	}
	if reporter.calls != 0 {
		t.Fatalf("reporter called %d times for rejected requests", reporter.calls)
	}

	since := "2026-04-01T00:00:00Z"
	until := "2026-04-02T00:00:00Z"
	rec := h.do(t, "GET", "/v1/reports/factory?workspace=ws-1&since="+since+"&until="+until, userToken, "", "")
	if rec.Code != 200 {
		t.Fatalf("report status = %d: %s", rec.Code, rec.Body.String())
	}
	if reporter.calls != 1 || reporter.query.Workspace != "ws-1" {
		t.Fatalf("reporter query = %+v calls=%d", reporter.query, reporter.calls)
	}
	wantSince, _ := time.Parse(time.RFC3339, since)
	wantUntil, _ := time.Parse(time.RFC3339, until)
	if !reporter.query.Since.Equal(wantSince) || !reporter.query.Until.Equal(wantUntil) {
		t.Fatalf("query window = %s..%s", reporter.query.Since, reporter.query.Until)
	}
	body := decode(t, rec)
	runs, _ := body["runs"].(map[string]any)
	if runs["total"] != float64(4) || runs["coding_first_try_success_rate"] != 0.5 {
		t.Fatalf("runs = %v", runs)
	}

	// A configured route with no reporter answers 503.
	missing := newHarness(t)
	if rec := missing.do(t, "GET", "/v1/reports/factory", userToken, "", ""); rec.Code != 503 {
		t.Fatalf("unconfigured report status = %d, want 503", rec.Code)
	}

	reporter.err = errors.New("query failed")
	if rec := h.do(t, "GET", "/v1/reports/factory", userToken, "", ""); rec.Code != 500 {
		t.Fatalf("reporter error status = %d, want 500", rec.Code)
	}
}
