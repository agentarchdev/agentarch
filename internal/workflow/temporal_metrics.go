package workflow

import (
	"time"

	"go.temporal.io/sdk/client"

	"github.com/agentarchdev/agentarch/internal/metrics"
)

// NewMetricsHandler adapts the SDK's metrics interface to the platform's
// registry.
//
// Workflow code records a run's terminal status, startup result, and budget
// classification through workflow.GetMetricsHandler. That handler is
// replay-aware: the SDK drops emissions while it rebuilds history, so a
// workflow task retry cannot count the same run twice. Activity retries are
// otherwise the wrong place for per-run counters.
//
// Only the names below are published. The SDK also emits its own workflow,
// activity, and gRPC metrics through this handler; they are ignored so the
// platform's series stay its own.
func NewMetricsHandler(m *metrics.Metrics) client.MetricsHandler {
	return &temporalMetrics{m: m}
}

type temporalMetrics struct {
	m    *metrics.Metrics
	tags map[string]string
}

var _ client.MetricsHandler = (*temporalMetrics)(nil)

func (h *temporalMetrics) WithTags(tags map[string]string) client.MetricsHandler {
	merged := make(map[string]string, len(h.tags)+len(tags))
	for k, v := range h.tags {
		merged[k] = v
	}
	for k, v := range tags {
		merged[k] = v
	}
	return &temporalMetrics{m: h.m, tags: merged}
}

func (h *temporalMetrics) Counter(name string) client.MetricsCounter {
	switch name {
	case metrics.TerminalCounterName:
		return counterFunc(func() { h.m.RunTerminalCount(h.tags["status"]) })
	case metrics.StartupCounterName:
		return counterFunc(func() { h.m.RunStartup(h.tags["result"]) })
	case metrics.BudgetCounterName:
		return counterFunc(func() { h.m.BudgetClassification(h.tags["result"]) })
	default:
		return noopCounter{}
	}
}

func (h *temporalMetrics) Gauge(string) client.MetricsGauge { return noopGauge{} }

func (h *temporalMetrics) Timer(name string) client.MetricsTimer {
	if name == metrics.RunDurationName {
		return timerFunc(func(d time.Duration) {
			h.m.RunTerminalDuration(h.tags["status"], d)
		})
	}
	return noopTimer{}
}

type counterFunc func()

func (f counterFunc) Inc(int64) { f() }

type timerFunc func(time.Duration)

func (f timerFunc) Record(d time.Duration) { f(d) }

type noopCounter struct{}

func (noopCounter) Inc(int64) {}

type noopGauge struct{}

func (noopGauge) Update(float64) {}

type noopTimer struct{}

func (noopTimer) Record(time.Duration) {}
