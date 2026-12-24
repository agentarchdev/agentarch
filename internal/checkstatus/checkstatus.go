// Package checkstatus stores the observed GitHub check_run status for a pull
// request head commit and evaluates whether a workspace's required checks are
// ready.
//
// Observations are keyed by repository, head commit, and check name, so a
// check_run that carries no pull request link still records status for the
// managed branch's commit. The latest observation wins; a redelivered older
// event cannot erase a newer result.
package checkstatus

import (
	"context"
	"sort"
	"strings"
	"time"
)

// Observation is one completed or pending check_run delivery.
type Observation struct {
	Repository string
	HeadSHA    string
	Name       string
	// Status is GitHub's check_run status: completed, queued, in_progress,
	// waiting, requested, pending, or another provider value.
	Status string
	// Conclusion is the lower-case completed conclusion, empty while pending.
	Conclusion string
	App        string
	DeliveryID string
	ObservedAt time.Time
}

// Check is one stored status for a check name at a head commit.
type Check struct {
	Name       string    `json:"name"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion,omitempty"`
	App        string    `json:"app,omitempty"`
	ObservedAt time.Time `json:"observed_at"`
}

// Readiness is the result of comparing required check names with observed
// statuses. Ready is true only when every required check has a completed
// success or neutral conclusion.
type Readiness struct {
	Ready    bool     `json:"ready"`
	Required []string `json:"required,omitempty"`
	Missing  []string `json:"missing,omitempty"`
	Pending  []string `json:"pending,omitempty"`
	Skipped  []string `json:"skipped,omitempty"`
	Failed   []string `json:"failed,omitempty"`
	// Note carries a short platform reason when the status lookup could not be
	// performed (no pull request, no head, no store, or a lookup error).
	Note string `json:"note,omitempty"`
}

// Recorder persists check observations.
type Recorder interface {
	Record(ctx context.Context, obs Observation) error
}

// Reader reads stored checks for one repository and head commit.
type Reader interface {
	List(ctx context.Context, repository, headSHA string) ([]Check, error)
}

// Store is the read/write check status store.
type Store interface {
	Recorder
	Reader
}

// Evaluate compares required check names against the observed statuses.
// A required check is ready only when its latest observation is completed with
// a success or neutral conclusion. A missing, pending, skipped, failed, or
// otherwise non-success conclusion is reported separately and keeps the
// readiness false.
func Evaluate(required []string, checks []Check) Readiness {
	required = NormalizeRequired(required)
	readiness := Readiness{Required: append([]string(nil), required...)}
	byName := make(map[string]Check, len(checks))
	for _, check := range checks {
		name := strings.TrimSpace(check.Name)
		if name == "" {
			continue
		}
		byName[name] = check
	}
	for _, name := range required {
		check, ok := byName[name]
		if !ok {
			readiness.Missing = append(readiness.Missing, name)
			continue
		}
		status := strings.ToLower(strings.TrimSpace(check.Status))
		conclusion := strings.ToLower(strings.TrimSpace(check.Conclusion))
		if status != "" && status != "completed" {
			readiness.Pending = append(readiness.Pending, name)
			continue
		}
		switch conclusion {
		case "success", "neutral":
		case "skipped":
			readiness.Skipped = append(readiness.Skipped, name)
		case "":
			readiness.Pending = append(readiness.Pending, name)
		default:
			readiness.Failed = append(readiness.Failed, name)
		}
	}
	readiness.Ready = len(readiness.Missing) == 0 && len(readiness.Pending) == 0 &&
		len(readiness.Skipped) == 0 && len(readiness.Failed) == 0
	return readiness
}

// NormalizeRequired trims names, drops empty entries, and preserves the
// caller's order.
func NormalizeRequired(required []string) []string {
	names := make([]string, 0, len(required))
	seen := make(map[string]bool, len(required))
	for _, raw := range required {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

// SortChecks returns checks ordered by name for deterministic presentation.
func SortChecks(checks []Check) []Check {
	sorted := append([]Check(nil), checks...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	return sorted
}
