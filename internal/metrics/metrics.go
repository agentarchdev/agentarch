// Package metrics is the control plane's Prometheus surface.
//
// It holds only bounded labels: a caller passes an enumerated outcome or a
// fixed route name, never a run id, key alias, workspace, project, spec, card,
// agent, model, or error string. Run identity belongs in logs and traces, not
// in a metric label.
package metrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Names emitted from workflow code through the SDK's replay-aware metrics
// handler. The handler records an incident once per workflow execution, so a
// retried activity cannot double count.
const (
	TerminalCounterName = "agentarch_run_terminal_total"
	RunDurationName     = "agentarch_run_duration_seconds"
	StartupCounterName  = "agentarch_run_startup_total"
	BudgetCounterName   = "agentarch_budget_classification_total"
)

// Metrics is the process-wide collector set. A nil *Metrics is safe to call:
// every method is a no-op, so tests and tools built without metrics need no
// special case.
type Metrics struct {
	registry *prometheus.Registry

	httpRequests     *prometheus.CounterVec
	httpDuration     *prometheus.HistogramVec
	runCreates       *prometheus.CounterVec
	createDuration   *prometheus.HistogramVec
	runTerminal      *prometheus.CounterVec
	runDuration      *prometheus.HistogramVec
	runStartup       *prometheus.CounterVec
	runSpend         prometheus.Histogram
	keyRevokes       *prometheus.CounterVec
	revokeDuration   *prometheus.HistogramVec
	handoffs         *prometheus.CounterVec
	temporalQuery    *prometheus.CounterVec
	budgetClass      *prometheus.CounterVec
	sandboxCreate    prometheus.Histogram
	workerUp         prometheus.Gauge
	factoryReport    *prometheus.GaugeVec
	queueDepth       prometheus.Gauge
	queueOldest      prometheus.Gauge
	queueWait        prometheus.Histogram
	cardReconcile    *prometheus.CounterVec
	cardReconcileAge prometheus.Histogram
}

// New builds an isolated registry. The control plane creates one and passes it
// to the API, the activities, and the projection, so no package needs a
// package-level registry.
func New() *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "agentarch_http_requests_total",
			Help: "HTTP requests by route, method, and status.",
		}, []string{"route", "method", "status"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "agentarch_http_request_duration_seconds",
			Help:    "HTTP request latency by route, method, and status.",
			Buckets: prometheus.DefBuckets,
		}, []string{"route", "method", "status"}),
		runCreates: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "agentarch_run_creates_total",
			Help: "Run create attempts by outcome.",
		}, []string{"outcome"}),
		createDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "agentarch_run_create_duration_seconds",
			Help:    "Run create handling time by outcome.",
			Buckets: prometheus.DefBuckets,
		}, []string{"outcome"}),
		runTerminal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "agentarch_run_terminal_total",
			Help: "Runs that reached a terminal status.",
		}, []string{"status"}),
		runDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "agentarch_run_duration_seconds",
			Help: "Run wall-clock time from create to terminal status.",
			Buckets: []float64{
				30, 60, 120, 300, 600, 900, 1800, 3600, 7200,
			},
		}, []string{"status"}),
		runStartup: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "agentarch_run_startup_total",
			Help: "Run startup outcomes.",
		}, []string{"result"}),
		runSpend: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "agentarch_run_spend_usd",
			Help:    "Run spend at terminal classification, in USD.",
			Buckets: []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5, 10},
		}),
		keyRevokes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "agentarch_key_revoke_total",
			Help: "Run key revoke attempts by result.",
		}, []string{"result"}),
		revokeDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "agentarch_key_revoke_duration_seconds",
			Help:    "Run key revoke latency by result.",
			Buckets: prometheus.DefBuckets,
		}, []string{"result"}),
		handoffs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "agentarch_board_handoff_total",
			Help: "Board handoff attempts by result.",
		}, []string{"result"}),
		temporalQuery: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "agentarch_temporal_query_total",
			Help: "Temporal run query attempts by result.",
		}, []string{"result"}),
		budgetClass: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "agentarch_budget_classification_total",
			Help: "Budget classifications by result.",
		}, []string{"result"}),
		sandboxCreate: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "agentarch_sandbox_create_duration_seconds",
			Help:    "Sandbox creation latency.",
			Buckets: prometheus.DefBuckets,
		}),
		workerUp: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "agentarch_worker_up",
			Help: "1 when the run workflow worker is running.",
		}),
		factoryReport: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "agentarch_factory_report_value",
			Help: "Factory outcome scoreboard values by fixed metric name and rolling window.",
		}, []string{"metric", "window"}),
		queueDepth: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "agentarch_run_queue_depth",
			Help: "Runs currently waiting in the concurrency queue.",
		}),
		queueOldest: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "agentarch_run_queue_oldest_age_seconds",
			Help: "Age in seconds of the oldest run waiting in the concurrency queue.",
		}),
		queueWait: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "agentarch_run_queue_wait_seconds",
			Help:    "Time in seconds from enqueue to workflow start.",
			Buckets: []float64{1, 5, 15, 30, 60, 120, 300, 600, 1800, 3600},
		}),
		cardReconcile: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "agentarch_card_reconcile_total",
			Help: "Reconciled missed card deliveries by result (healed or stale past SLA).",
		}, []string{"result"}),
		cardReconcileAge: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "agentarch_card_reconcile_age_seconds",
			Help:    "Age in seconds of a reconciled card stage run.",
			Buckets: []float64{10, 30, 60, 300, 900, 3600, 86400},
		}),
	}
	m.registry.MustRegister(
		m.httpRequests, m.httpDuration, m.runCreates, m.createDuration,
		m.runTerminal, m.runDuration, m.runStartup, m.runSpend,
		m.keyRevokes, m.revokeDuration, m.handoffs, m.temporalQuery,
		m.budgetClass, m.sandboxCreate, m.workerUp, m.factoryReport,
		m.queueDepth, m.queueOldest, m.queueWait, m.cardReconcile, m.cardReconcileAge,
	)
	return m
}

// Handler serves the registry in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// Gatherer exposes the registry to tests that assert what a caller recorded.
func (m *Metrics) Gatherer() prometheus.Gatherer {
	return m.registry
}

// HTTPRequest records one request. route is a fixed handler name, and status
// is the HTTP code the client received.
func (m *Metrics) HTTPRequest(route, method string, status int, d time.Duration) {
	if m == nil {
		return
	}
	code := http.StatusText(status)
	if code == "" {
		code = "unknown"
	}
	m.httpRequests.WithLabelValues(route, method, code).Inc()
	m.httpDuration.WithLabelValues(route, method, code).Observe(d.Seconds())
}

// CreateOutcome records one POST /v1/runs attempt.
func (m *Metrics) CreateOutcome(outcome string, d time.Duration) {
	if m == nil {
		return
	}
	m.runCreates.WithLabelValues(outcome).Inc()
	m.createDuration.WithLabelValues(outcome).Observe(d.Seconds())
}

// RunTerminalCount records one run reaching a terminal status. Runs record it
// from workflow code, where the SDK suppresses replay, so a retried activity
// cannot count the same run twice.
func (m *Metrics) RunTerminalCount(status string) {
	if m == nil {
		return
	}
	m.runTerminal.WithLabelValues(status).Inc()
}

// RunTerminalDuration records one run's wall-clock duration.
func (m *Metrics) RunTerminalDuration(status string, d time.Duration) {
	if m == nil {
		return
	}
	m.runDuration.WithLabelValues(status).Observe(d.Seconds())
}

// RunStartup records how a run's readiness wait ended.
func (m *Metrics) RunStartup(result string) {
	if m == nil {
		return
	}
	m.runStartup.WithLabelValues(result).Inc()
}

// RunSpend records a run's classified spend. Spend is a distribution, so it
// stays useful without tenant labels.
func (m *Metrics) RunSpend(usd float64) {
	if m == nil {
		return
	}
	m.runSpend.Observe(usd)
}

// KeyRevoke records one revoke attempt.
func (m *Metrics) KeyRevoke(result string, d time.Duration) {
	if m == nil {
		return
	}
	m.keyRevokes.WithLabelValues(result).Inc()
	m.revokeDuration.WithLabelValues(result).Observe(d.Seconds())
}

// BoardHandoff records one handoff attempt.
func (m *Metrics) BoardHandoff(result string) {
	if m == nil {
		return
	}
	m.handoffs.WithLabelValues(result).Inc()
}

// TemporalQuery records one run query attempt.
func (m *Metrics) TemporalQuery(result string) {
	if m == nil {
		return
	}
	m.temporalQuery.WithLabelValues(result).Inc()
}

// BudgetClassification records one budget classification.
func (m *Metrics) BudgetClassification(result string) {
	if m == nil {
		return
	}
	m.budgetClass.WithLabelValues(result).Inc()
}

// SandboxCreate records one Sandbox creation attempt's latency.
func (m *Metrics) SandboxCreate(d time.Duration) {
	if m == nil {
		return
	}
	m.sandboxCreate.Observe(d.Seconds())
}

// RunQueue publishes the current queue depth and oldest wait age. A nil
// Metrics is a no-op.
func (m *Metrics) RunQueue(depth int, oldest time.Duration) {
	if m == nil {
		return
	}
	m.queueDepth.Set(float64(depth))
	if oldest < 0 {
		oldest = 0
	}
	m.queueOldest.Set(oldest.Seconds())
}

// RunQueueWait records the wait from enqueue to workflow start.
func (m *Metrics) RunQueueWait(d time.Duration) {
	if m == nil {
		return
	}
	if d < 0 {
		d = 0
	}
	m.queueWait.Observe(d.Seconds())
}

// CardReconcile records one successful reconciliation of a missed card
// delivery, its result (healed or stale), and the run's age.
func (m *Metrics) CardReconcile(result string, age time.Duration) {
	if m == nil {
		return
	}
	m.cardReconcile.WithLabelValues(result).Inc()
	if age < 0 {
		age = 0
	}
	m.cardReconcileAge.Observe(age.Seconds())
}

// SetWorkerUp reports whether the run workflow worker is running.
func (m *Metrics) SetWorkerUp(up bool) {
	if m == nil {
		return
	}
	if up {
		m.workerUp.Set(1)
		return
	}
	m.workerUp.Set(0)
}

// SetFactoryReport publishes one rolling-window scoreboard snapshot. window
// is a fixed label ("24h", "7d", "30d") and keys are the enumerated metric
// names from factoryreport.Report.MetricValues, so both labels stay bounded.
func (m *Metrics) SetFactoryReport(window string, values map[string]float64) {
	if m == nil || window == "" {
		return
	}
	for metric, value := range values {
		if metric == "" {
			continue
		}
		m.factoryReport.WithLabelValues(metric, window).Set(value)
	}
}
