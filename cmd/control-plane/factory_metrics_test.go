package main

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/factoryreport"
	"github.com/agentarchdev/agentarch/internal/metrics"
)

type fakeFactoryReporter struct {
	queries []factoryreport.Query
}

func (f *fakeFactoryReporter) Report(_ context.Context, q factoryreport.Query) (factoryreport.Report, error) {
	f.queries = append(f.queries, q)
	return factoryreport.Report{
		Runs: factoryreport.RunSummary{Total: 3},
	}, nil
}

func TestRefreshFactoryMetricsPublishesEveryWindow(t *testing.T) {
	reporter := &fakeFactoryReporter{}
	metricSet := metrics.New()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	refreshFactoryMetrics(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), reporter, metricSet, time.Hour)

	if len(reporter.queries) != len(factoryReportWindows) {
		t.Fatalf("reporter queries = %d, want %d", len(reporter.queries), len(factoryReportWindows))
	}
	for i, query := range reporter.queries {
		want := factoryReportWindows[i].window
		if got := query.Until.Sub(query.Since); got != want {
			t.Fatalf("query %d window = %s, want %s", i, got, want)
		}
	}
	families, err := metricSet.Gatherer().Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	found := map[string]bool{}
	for _, family := range families {
		if family.GetName() != "agentarch_factory_report_value" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["metric"] == "runs_total" {
				found[labels["window"]] = metric.GetGauge().GetValue() == 3
			}
		}
	}
	for _, window := range factoryReportWindows {
		if !found[window.label] {
			t.Fatalf("missing runs_total gauge for window %q: %v", window.label, found)
		}
	}
}
