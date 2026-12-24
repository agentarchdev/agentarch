package factoryreport

import "strings"

// QueueSummary reports concurrency-queue activity in the window. Queued is
// the number of runs still waiting when the snapshot was read; Dispatched is
// the number of queued runs whose workflow start was observed. Median wait and
// oldest queued age are omitted when there is no sample.
type QueueSummary struct {
	Queued              int      `json:"queued"`
	Dispatched          int      `json:"dispatched"`
	MedianWaitSeconds   *float64 `json:"median_wait_seconds,omitempty"`
	OldestQueuedSeconds *float64 `json:"oldest_queued_seconds,omitempty"`
}

func computeQueue(q Query, snapshot Snapshot) QueueSummary {
	var summary QueueSummary
	waits := make([]float64, 0)
	oldest := 0.0
	for _, run := range snapshot.Runs {
		if strings.TrimSpace(run.Status) == "queued" {
			summary.Queued++
			if !run.CreatedAt.IsZero() {
				age := q.Until.Sub(run.CreatedAt).Seconds()
				if age > oldest {
					oldest = age
				}
			}
		}
	}
	for _, d := range snapshot.Decisions {
		if d.Kind != "queue_dispatched" {
			continue
		}
		at := d.OccurredAt.UTC()
		if at.Before(q.Since) || !at.Before(q.Until) {
			continue
		}
		summary.Dispatched++
		wait := floatOutcome(d.Outcome, "wait_seconds")
		if wait < 0 {
			wait = 0
		}
		waits = append(waits, wait)
	}
	summary.MedianWaitSeconds = medianPointer(waits)
	if summary.Queued > 0 && oldest > 0 {
		summary.OldestQueuedSeconds = &oldest
	}
	return summary
}
