// Package factoryreport computes the factory outcome scoreboard from the
// durable run records and decision ledger.
//
// The report is read-only. It deliberately reports what the stored data can
// prove, and leaves a value absent or zero rather than estimating it from a
// different source: rates are 0 when no decided item exists, and a median is
// omitted when there is no pair to measure. Card failures whose reason is
// "PR was merged" belong to the pull-request outcome, not to the failure rate.
package factoryreport

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefaultWindow is the report window used when the caller names no bounds.
const DefaultWindow = 7 * 24 * time.Hour

// ErrInvalidWindow reports a query whose since is not before its until.
var ErrInvalidWindow = errors.New("factoryreport: since must be before until")

// Query selects one workspace (empty means all workspaces) and one time window.
type Query struct {
	Workspace string
	Since     time.Time
	Until     time.Time
}

// Normalize fills the default window and puts timestamps in UTC.
func (q Query) Normalize(now time.Time) (Query, error) {
	q.Workspace = strings.TrimSpace(q.Workspace)
	if now.IsZero() {
		now = time.Now()
	}
	until := q.Until
	if until.IsZero() {
		until = now
	}
	until = until.UTC()
	since := q.Since
	if since.IsZero() {
		since = until.Add(-DefaultWindow)
	}
	since = since.UTC()
	if !since.Before(until) {
		return Query{}, ErrInvalidWindow
	}
	q.Since, q.Until = since, until
	return q, nil
}

// RunSample is the bounded run projection the scoreboard reads.
type RunSample struct {
	RunID              string
	WorkspaceID        string
	Kind               string
	Status             string
	Attempt            int
	PRUpdate           bool
	VerificationResult string
	LessonIDs          []string
	CardKey            string
	BudgetUSD          float64
	CreatedAt          time.Time
}

// DecisionSample is one ledger entry the scoreboard reads. Only the outcome
// keys named by the report are interpreted; the rest stay unread.
type DecisionSample struct {
	ID                string
	Kind              string
	OccurredAt        time.Time
	CardKey           string
	RunID             string
	PullRequestRepo   string
	PullRequestNumber int64
	PullRequestURL    string
	Outcome           map[string]any
}

// LessonObservation is the bounded lesson metadata the report uses for
// curation warnings. Lesson text is never needed.
type LessonObservation struct {
	ID        string
	Workspace string
	Role      string
	Trigger   string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// SpecialistSample is one stored specialist workflow result in the window.
type SpecialistSample struct {
	ID         string
	Workspace  string
	Workflow   string
	Status     string
	SpendUSD   float64
	SpendKnown bool
	CreatedAt  time.Time
}

// Snapshot is the source data for one Query.
type Snapshot struct {
	Runs        []RunSample
	Decisions   []DecisionSample
	Lessons     []LessonObservation
	Specialists []SpecialistSample
}

// Source reads the scoreboard inputs. Implementations apply the Query's
// workspace and time filters.
type Source interface {
	Snapshot(ctx context.Context, q Query) (Snapshot, error)
}

// Reporter answers one scoreboard query.
type Reporter interface {
	Report(ctx context.Context, q Query) (Report, error)
}

// Service resolves defaults and computes a report from a Source.
type Service struct {
	Source Source
	// Lessons supplies current lesson metadata for curation warnings. Nil
	// leaves lessons empty in the report.
	Lessons LessonSource
	Now     func() time.Time
}

// NewService returns a service over source using the wall clock.
func NewService(source Source) *Service {
	return &Service{Source: source, Now: time.Now}
}

// Report normalizes q, reads one snapshot and computes the report.
func (s *Service) Report(ctx context.Context, q Query) (Report, error) {
	if s == nil || s.Source == nil {
		return Report{}, errors.New("factoryreport: source is not configured")
	}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	normalized, err := q.Normalize(now)
	if err != nil {
		return Report{}, err
	}
	snapshot, err := s.Source.Snapshot(ctx, normalized)
	if err != nil {
		return Report{}, err
	}
	if s.Lessons != nil {
		lessons, err := s.Lessons.Lessons(ctx)
		if err != nil {
			return Report{}, err
		}
		snapshot.Lessons = lessons
	}
	return Compute(normalized, snapshot), nil
}

// Report is the scoreboard response shared by the API and CLI.
type Report struct {
	Workspace    string              `json:"workspace,omitempty"`
	Since        time.Time           `json:"since"`
	Until        time.Time           `json:"until"`
	Runs         RunSummary          `json:"runs"`
	Cards        CardSummary         `json:"cards"`
	Verification VerificationSummary `json:"verification"`
	PullRequests PullRequestSummary  `json:"pull_requests"`
	HumanGates   HumanGateSummary    `json:"human_gates"`
	Lessons      LessonSummary       `json:"lessons"`
	Cost         CostSummary         `json:"cost"`
	Queue        QueueSummary        `json:"queue"`
	Specialists  SpecialistSummary   `json:"specialists"`
}

// SpecialistSummary counts stored specialist workflow results and pass/fail
// outcome per workflow over the report window.
type SpecialistSummary struct {
	Total        int                                  `json:"total"`
	Passed       int                                  `json:"passed"`
	Failed       int                                  `json:"failed"`
	PassRate     float64                              `json:"pass_rate"`
	RecordedUSD  float64                              `json:"recorded_usd"`
	UnknownSpend int                                  `json:"unknown_spend"`
	ByWorkflow   map[string]SpecialistWorkflowSummary `json:"by_workflow,omitempty"`
}

// SpecialistWorkflowSummary counts one workflow's results.
type SpecialistWorkflowSummary struct {
	Total      int     `json:"total"`
	Passed     int     `json:"passed"`
	Failed     int     `json:"failed"`
	PassRate   float64 `json:"pass_rate"`
	SpendUSD   float64 `json:"spend_usd"`
	SpendKnown bool    `json:"spend_known"`
}

// RunSummary counts runs by kind and status and reports the coding first-try
// success rate. A first-try coding run is a card-started, non-follow-up
// coding run with attempt 1 that reached a terminal status.
type RunSummary struct {
	Total                     int            `json:"total"`
	ByKind                    map[string]int `json:"by_kind"`
	ByStatus                  map[string]int `json:"by_status"`
	CodingFirstTryTotal       int            `json:"coding_first_try_total"`
	CodingFirstTrySucceeded   int            `json:"coding_first_try_succeeded"`
	CodingFirstTrySuccessRate float64        `json:"coding_first_try_success_rate"`
	FollowUpRuns              int            `json:"follow_up_runs"`
}

// CardSummary reports per-card attempts and rework events. MeanAttempts is
// the mean of the highest attempt seen per card, so a fresh card counts as 1.
type CardSummary struct {
	Started      int     `json:"started"`
	WithRework   int     `json:"with_rework"`
	ReworkRate   float64 `json:"rework_rate"`
	MeanAttempts float64 `json:"mean_attempts"`
	ReworkEvents int     `json:"rework_events"`
	ReworkStops  int     `json:"rework_stops"`
}

// VerificationSummary reports independent verify runs. PassRate is over
// decided runs (passed + failed); first-try counts only attempt 1.
type VerificationSummary struct {
	Total            int     `json:"total"`
	Passed           int     `json:"passed"`
	Failed           int     `json:"failed"`
	Pending          int     `json:"pending"`
	PassRate         float64 `json:"pass_rate"`
	FirstTryTotal    int     `json:"first_try_total"`
	FirstTryPassed   int     `json:"first_try_passed"`
	FirstTryPassRate float64 `json:"first_try_pass_rate"`
}

// PullRequestSummary reports linked pull requests observed opened and merged
// in the window. A merged pull request is a card failure with the exact
// reason "PR was merged"; it is counted here and not as a coding failure.
// MedianOpenToMergeSeconds is omitted when no opened/merged pair exists.
type PullRequestSummary struct {
	Opened                   int      `json:"opened"`
	Merged                   int      `json:"merged"`
	MedianOpenToMergeSeconds *float64 `json:"median_open_to_merge_seconds,omitempty"`
}

// HumanGateSummary reports human gate decisions, escalations, and pending
// waits. MedianWaitSeconds covers approved gates whose handoff is in the
// snapshot; Pending and MedianPendingWaitSeconds cover cards still parked at
// a human gate at the query's until time.
type HumanGateSummary struct {
	Approvals                int      `json:"approvals"`
	Refusals                 int      `json:"refusals"`
	Escalations              int      `json:"escalations"`
	Pending                  int      `json:"pending"`
	MedianWaitSeconds        *float64 `json:"median_wait_seconds,omitempty"`
	MedianPendingWaitSeconds *float64 `json:"median_pending_wait_seconds,omitempty"`
}

// LessonSummary reports lesson citations carried by runs in the window,
// per-lesson citation counts, post-merge recurrence of the same trigger/role,
// and bounded curation warnings. Per-lesson detail stays in the API/CLI and is
// never emitted as Prometheus labels.
type LessonSummary struct {
	CitedRuns        int                `json:"cited_runs"`
	Citations        int                `json:"citations"`
	Unique           int                `json:"unique"`
	ByLesson         map[string]int     `json:"by_lesson,omitempty"`
	NearExpiry       int                `json:"near_expiry"`
	Expired          int                `json:"expired"`
	Uncited          int                `json:"uncited"`
	RecurrenceEvents int                `json:"recurrence_events"`
	Warnings         []LessonWarning    `json:"warnings,omitempty"`
	Recurrences      []LessonRecurrence `json:"recurrences,omitempty"`
}

// LessonWarning is one bounded curation warning.
type LessonWarning struct {
	LessonID  string    `json:"lesson_id"`
	Workspace string    `json:"workspace,omitempty"`
	Kind      string    `json:"kind"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	Citations int       `json:"citations"`
}

// LessonRecurrence counts rejection events with the same workspace, role and
// trigger after the lesson merged.
type LessonRecurrence struct {
	LessonID       string     `json:"lesson_id"`
	Workspace      string     `json:"workspace,omitempty"`
	Role           string     `json:"role,omitempty"`
	Trigger        string     `json:"trigger,omitempty"`
	MergedAt       time.Time  `json:"merged_at"`
	Recurrences    int        `json:"recurrences"`
	LastOccurredAt *time.Time `json:"last_occurred_at,omitempty"`
}

// Lesson curation warning kinds and windows.
const (
	LessonWarningNearExpiry = "near_expiry"
	LessonWarningExpired    = "expired"
	LessonWarningUncited    = "uncited"
	LessonNearExpiryWindow  = 14 * 24 * time.Hour
	LessonUncitedStaleAfter = 30 * 24 * time.Hour
)

// LessonSource supplies current lesson metadata for report warnings.
type LessonSource interface {
	Lessons(ctx context.Context) ([]LessonObservation, error)
}

// Compute builds the report from an already-filtered snapshot.
func Compute(q Query, snapshot Snapshot) Report {
	report := Report{
		Workspace: q.Workspace,
		Since:     q.Since.UTC(),
		Until:     q.Until.UTC(),
		Runs: RunSummary{
			ByKind:   map[string]int{},
			ByStatus: map[string]int{},
		},
	}
	inWindow := func(at time.Time) bool {
		return !at.Before(q.Since) && at.Before(q.Until)
	}

	lessons := map[string]bool{}
	lessonCounts := map[string]int{}
	for _, run := range snapshot.Runs {
		report.Runs.Total++
		kind := strings.TrimSpace(run.Kind)
		if kind == "" {
			kind = "unknown"
		}
		report.Runs.ByKind[kind]++
		status := strings.TrimSpace(run.Status)
		if status == "" {
			status = "unknown"
		}
		report.Runs.ByStatus[status]++
		if run.PRUpdate {
			report.Runs.FollowUpRuns++
		}
		if len(run.LessonIDs) > 0 {
			report.Lessons.CitedRuns++
			report.Lessons.Citations += len(run.LessonIDs)
			for _, id := range run.LessonIDs {
				if id = strings.TrimSpace(id); id != "" {
					lessons[id] = true
					lessonCounts[id]++
				}
			}
		}
		if kind == "coding" && !run.PRUpdate && run.Attempt == 1 && terminalStatus(status) {
			report.Runs.CodingFirstTryTotal++
			if status == "succeeded" {
				report.Runs.CodingFirstTrySucceeded++
			}
		}
		if kind == "verify" {
			report.Verification.Total++
			result := strings.ToLower(strings.TrimSpace(run.VerificationResult))
			decided := false
			switch result {
			case "pass", "passed":
				report.Verification.Passed++
				decided = true
			case "fail", "failed":
				report.Verification.Failed++
				decided = true
			default:
				report.Verification.Pending++
			}
			if decided && run.Attempt == 1 {
				report.Verification.FirstTryTotal++
				if result == "pass" || result == "passed" {
					report.Verification.FirstTryPassed++
				}
			}
		}
	}
	report.Runs.CodingFirstTrySuccessRate = ratio(
		report.Runs.CodingFirstTrySucceeded, report.Runs.CodingFirstTryTotal)
	report.Verification.PassRate = ratio(
		report.Verification.Passed, report.Verification.Passed+report.Verification.Failed)
	report.Verification.FirstTryPassRate = ratio(
		report.Verification.FirstTryPassed, report.Verification.FirstTryTotal)
	report.Lessons.Unique = len(lessons)
	if len(lessonCounts) > 0 {
		report.Lessons.ByLesson = lessonCounts
	}
	computeLessonCuration(q, snapshot, lessonCounts, &report)

	// Card attempts and rework events.
	cardAttempts := map[string]int{}
	handoffsByCardColumn := map[string][]time.Time{}
	approvals := make([]DecisionSample, 0)
	type parkedGate struct {
		cardKey  string
		column   string
		attempt  int
		parkedAt time.Time
	}
	parkedGates := map[string]parkedGate{}
	for _, d := range snapshot.Decisions {
		at := d.OccurredAt.UTC()
		switch d.Kind {
		case "stage_started":
			if !inWindow(at) || strings.TrimSpace(d.CardKey) == "" {
				continue
			}
			attempt := intOutcome(d.Outcome, "attempt")
			if attempt < 1 {
				attempt = 1
			}
			if attempt > cardAttempts[d.CardKey] {
				cardAttempts[d.CardKey] = attempt
			}
		case "rework_recorded":
			if !inWindow(at) {
				continue
			}
			if boolOutcome(d.Outcome, "stopped") {
				report.Cards.ReworkStops++
			} else {
				report.Cards.ReworkEvents++
			}
		case "handoff_recorded":
			if column := stringOutcome(d.Outcome, "column"); column != "" && d.CardKey != "" {
				key := d.CardKey + "\x00" + column
				handoffsByCardColumn[key] = append(handoffsByCardColumn[key], at)
			}
		case "approval_recorded":
			if inWindow(at) {
				report.HumanGates.Approvals++
				approvals = append(approvals, d)
			}
		case "gate_refused":
			if inWindow(at) {
				report.HumanGates.Refusals++
			}
		case "gate_escalated":
			if inWindow(at) {
				report.HumanGates.Escalations++
			}
		case "gate_parked":
			column := stringOutcome(d.Outcome, "column")
			if column == "" || d.CardKey == "" || !at.Before(q.Until) {
				continue
			}
			attempt := intOutcome(d.Outcome, "attempt")
			key := d.CardKey + "\x00" + column + "\x00" + strconv.Itoa(attempt)
			if existing, ok := parkedGates[key]; !ok || at.After(existing.parkedAt) {
				parkedGates[key] = parkedGate{cardKey: d.CardKey, column: column, attempt: attempt, parkedAt: at}
			}
		}
	}
	report.Cards.Started = len(cardAttempts)
	totalAttempts := 0
	for _, attempt := range cardAttempts {
		totalAttempts += attempt
		if attempt > 1 {
			report.Cards.WithRework++
		}
	}
	report.Cards.ReworkRate = ratio(report.Cards.WithRework, report.Cards.Started)
	report.Cards.MeanAttempts = ratio(totalAttempts, report.Cards.Started)

	// Human gate wait: the latest handoff into the gate column at or before
	// the approval.
	var waits []float64
	for _, approval := range approvals {
		column := stringOutcome(approval.Outcome, "column")
		if column == "" || approval.CardKey == "" {
			continue
		}
		key := approval.CardKey + "\x00" + column
		var parked time.Time
		for _, at := range handoffsByCardColumn[key] {
			if !at.After(approval.OccurredAt) && at.After(parked) {
				parked = at
			}
		}
		if !parked.IsZero() && !approval.OccurredAt.Before(parked) {
			waits = append(waits, approval.OccurredAt.Sub(parked).Seconds())
		}
	}
	report.HumanGates.MedianWaitSeconds = medianPointer(waits)

	var pendingWaits []float64
	for _, parked := range parkedGates {
		resolved := false
		for _, approval := range snapshot.Decisions {
			if approval.Kind != "approval_recorded" || approval.CardKey != parked.cardKey ||
				stringOutcome(approval.Outcome, "column") != parked.column {
				continue
			}
			if parked.attempt > 0 {
				attempt := intOutcome(approval.Outcome, "attempt")
				if attempt > 0 && attempt != parked.attempt {
					continue
				}
			}
			if !approval.OccurredAt.Before(parked.parkedAt) {
				resolved = true
				break
			}
		}
		if resolved || !parked.parkedAt.Before(q.Until) {
			continue
		}
		pendingWaits = append(pendingWaits, q.Until.Sub(parked.parkedAt).Seconds())
	}
	report.HumanGates.Pending = len(pendingWaits)
	report.HumanGates.MedianPendingWaitSeconds = medianPointer(pendingWaits)

	// Linked pull request open/merge pair. Earliest handoff with a pull
	// request is its open observation; a card_failed entry with the exact
	// merge reason is its merge observation.
	openTimes := map[string]time.Time{}
	mergeTimes := map[string]time.Time{}
	for _, d := range snapshot.Decisions {
		at := d.OccurredAt.UTC()
		if d.PullRequestRepo == "" || d.PullRequestNumber <= 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(d.PullRequestRepo)) + "#" + strconv.FormatInt(d.PullRequestNumber, 10)
		switch d.Kind {
		case "handoff_recorded":
			if at.Before(q.Until) {
				if existing, ok := openTimes[key]; !ok || at.Before(existing) {
					openTimes[key] = at
				}
			}
		case "card_failed":
			if inWindow(at) && stringOutcome(d.Outcome, "reason") == "PR was merged" {
				if existing, ok := mergeTimes[key]; !ok || at.Before(existing) {
					mergeTimes[key] = at
				}
			}
		}
	}
	for _, at := range openTimes {
		if inWindow(at) {
			report.PullRequests.Opened++
		}
	}
	report.PullRequests.Merged = len(mergeTimes)
	var mergeDurations []float64
	for key, mergedAt := range mergeTimes {
		openedAt, ok := openTimes[key]
		if !ok || mergedAt.Before(openedAt) {
			continue
		}
		mergeDurations = append(mergeDurations, mergedAt.Sub(openedAt).Seconds())
	}
	report.PullRequests.MedianOpenToMergeSeconds = medianPointer(mergeDurations)
	report.Cost = computeCost(q, snapshot)
	report.Queue = computeQueue(q, snapshot)

	// Specialist workflow results.
	for _, sample := range snapshot.Specialists {
		workflow := strings.TrimSpace(sample.Workflow)
		if workflow == "" {
			workflow = "unknown"
		}
		report.Specialists.Total++
		if report.Specialists.ByWorkflow == nil {
			report.Specialists.ByWorkflow = map[string]SpecialistWorkflowSummary{}
		}
		item, existed := report.Specialists.ByWorkflow[workflow]
		if !existed {
			item = SpecialistWorkflowSummary{SpendKnown: true}
		}
		item.Total++
		if sample.SpendKnown {
			item.SpendUSD += sample.SpendUSD
			report.Specialists.RecordedUSD += sample.SpendUSD
		} else {
			item.SpendKnown = false
			report.Specialists.UnknownSpend++
		}
		status := strings.ToLower(strings.TrimSpace(sample.Status))
		switch status {
		case "pass", "passed":
			report.Specialists.Passed++
			item.Passed++
		case "fail", "failed":
			report.Specialists.Failed++
			item.Failed++
		}
		report.Specialists.ByWorkflow[workflow] = item
	}
	report.Specialists.PassRate = ratio(report.Specialists.Passed, report.Specialists.Passed+report.Specialists.Failed)
	for name, item := range report.Specialists.ByWorkflow {
		item.PassRate = ratio(item.Passed, item.Passed+item.Failed)
		report.Specialists.ByWorkflow[name] = item
	}
	return report
}

// MetricValues returns the fixed enumerated gauge values for the report. A
// missing median is reported as 0 so dashboards can display "no data" from
// the paired count panels rather than an omitted series.
func (r Report) MetricValues() map[string]float64 {
	openToMerge := 0.0
	if r.PullRequests.MedianOpenToMergeSeconds != nil {
		openToMerge = *r.PullRequests.MedianOpenToMergeSeconds
	}
	gateWait := 0.0
	if r.HumanGates.MedianWaitSeconds != nil {
		gateWait = *r.HumanGates.MedianWaitSeconds
	}
	gatePendingMedian := 0.0
	if r.HumanGates.MedianPendingWaitSeconds != nil {
		gatePendingMedian = *r.HumanGates.MedianPendingWaitSeconds
	}
	costPerMergedPR := 0.0
	if r.Cost.CostPerMergedPRUSD != nil {
		costPerMergedPR = *r.Cost.CostPerMergedPRUSD
	}
	queueMedian := 0.0
	if r.Queue.MedianWaitSeconds != nil {
		queueMedian = *r.Queue.MedianWaitSeconds
	}
	queueOldest := 0.0
	if r.Queue.OldestQueuedSeconds != nil {
		queueOldest = *r.Queue.OldestQueuedSeconds
	}
	return map[string]float64{
		"runs_total":                                 float64(r.Runs.Total),
		"runs_coding_first_try_success_rate":         r.Runs.CodingFirstTrySuccessRate,
		"runs_follow_up":                             float64(r.Runs.FollowUpRuns),
		"cards_started":                              float64(r.Cards.Started),
		"cards_with_rework":                          float64(r.Cards.WithRework),
		"cards_rework_rate":                          r.Cards.ReworkRate,
		"cards_mean_attempts":                        r.Cards.MeanAttempts,
		"cards_rework_events":                        float64(r.Cards.ReworkEvents),
		"cards_rework_stops":                         float64(r.Cards.ReworkStops),
		"verify_total":                               float64(r.Verification.Total),
		"verify_pass_rate":                           r.Verification.PassRate,
		"verify_first_try_pass_rate":                 r.Verification.FirstTryPassRate,
		"pull_requests_opened":                       float64(r.PullRequests.Opened),
		"pull_requests_merged":                       float64(r.PullRequests.Merged),
		"pull_requests_open_to_merge_median_seconds": openToMerge,
		"human_gate_approvals":                       float64(r.HumanGates.Approvals),
		"human_gate_refusals":                        float64(r.HumanGates.Refusals),
		"human_gate_escalations":                     float64(r.HumanGates.Escalations),
		"human_gate_pending":                         float64(r.HumanGates.Pending),
		"human_gate_wait_median_seconds":             gateWait,
		"human_gate_pending_wait_median_seconds":     gatePendingMedian,
		"lessons_cited_runs":                         float64(r.Lessons.CitedRuns),
		"lessons_citations":                          float64(r.Lessons.Citations),
		"lessons_unique":                             float64(r.Lessons.Unique),
		"lessons_near_expiry":                        float64(r.Lessons.NearExpiry),
		"lessons_expired":                            float64(r.Lessons.Expired),
		"lessons_uncited":                            float64(r.Lessons.Uncited),
		"lessons_recurrence_events":                  float64(r.Lessons.RecurrenceEvents),
		"cost_recorded_usd":                          r.Cost.RecordedUSD,
		"cost_budgeted_usd":                          r.Cost.BudgetedUSD,
		"cost_known_runs":                            float64(r.Cost.KnownRuns),
		"cost_not_reported_rows":                     float64(r.Cost.NotReportedRuns + r.Cost.NotReportedLeaderTurns),
		"cost_per_merged_pr_usd":                     costPerMergedPR,
		"queue_queued":                               float64(r.Queue.Queued),
		"queue_dispatched":                           float64(r.Queue.Dispatched),
		"queue_median_wait_seconds":                  queueMedian,
		"queue_oldest_queued_age_seconds":            queueOldest,
		"specialists_total":                          float64(r.Specialists.Total),
		"specialists_passed":                         float64(r.Specialists.Passed),
		"specialists_failed":                         float64(r.Specialists.Failed),
		"specialists_pass_rate":                      r.Specialists.PassRate,
		"specialists_recorded_usd":                   r.Specialists.RecordedUSD,
		"specialists_unknown_spend":                  float64(r.Specialists.UnknownSpend),
	}
}

func terminalStatus(status string) bool {
	switch status {
	case "succeeded", "failed", "canceled", "budget_exhausted":
		return true
	default:
		return false
	}
}

func ratio(numerator, denominator int) float64 {
	if denominator <= 0 {
		return 0
	}
	return float64(numerator) / float64(denominator)
}

func medianPointer(values []float64) *float64 {
	if len(values) == 0 {
		return nil
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	middle := len(sorted) / 2
	var value float64
	if len(sorted)%2 == 1 {
		value = sorted[middle]
	} else {
		value = (sorted[middle-1] + sorted[middle]) / 2
	}
	return &value
}

func stringOutcome(outcome map[string]any, key string) string {
	if outcome == nil {
		return ""
	}
	value, ok := outcome[key]
	if !ok {
		return ""
	}
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func intOutcome(outcome map[string]any, key string) int {
	if outcome == nil {
		return 0
	}
	switch value := outcome[key].(type) {
	case float64:
		return int(value)
	case int:
		return value
	case int64:
		return int(value)
	default:
		return 0
	}
}

func boolOutcome(outcome map[string]any, key string) bool {
	if outcome == nil {
		return false
	}
	value, _ := outcome[key].(bool)
	return value
}
