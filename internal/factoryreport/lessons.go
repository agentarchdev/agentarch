package factoryreport

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/factory"
)

// FactoryLessonSource reads current lesson metadata from each allowed
// workspace snapshot. Shared lessons are deduplicated by id and workspace.
type FactoryLessonSource struct {
	Provider   factory.Provider
	Workspaces []string
}

// Lessons implements LessonSource.
func (s FactoryLessonSource) Lessons(ctx context.Context) ([]LessonObservation, error) {
	if s.Provider == nil {
		return nil, errors.New("factoryreport: no factory provider configured")
	}
	seen := map[string]bool{}
	var out []LessonObservation
	for _, workspace := range s.Workspaces {
		snapshot, err := s.Provider.Current(ctx, workspace)
		if errors.Is(err, factory.ErrNotConfigured) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, item := range snapshot.Lessons {
			key := item.Workspace + "\x00" + item.ID
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, LessonObservation{
				ID: item.ID, Workspace: item.Workspace, Role: item.Role,
				Trigger: item.Trigger, CreatedAt: item.CreatedAt, ExpiresAt: item.ExpiresAt,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Workspace != out[j].Workspace {
			return out[i].Workspace < out[j].Workspace
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func computeLessonCuration(q Query, snapshot Snapshot, citations map[string]int, report *Report) {
	// Curation warnings over current lessons matching the query workspace.
	seen := map[string]bool{}
	for _, lesson := range snapshot.Lessons {
		if strings.TrimSpace(lesson.ID) == "" {
			continue
		}
		if q.Workspace != "" && lesson.Workspace != "" && lesson.Workspace != q.Workspace && lesson.Workspace != "*" {
			continue
		}
		key := lesson.Workspace + "\x00" + lesson.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		count := citations[lesson.ID]
		expired := !q.Until.Before(lesson.ExpiresAt)
		switch {
		case expired:
			report.Lessons.Expired++
			report.Lessons.Warnings = append(report.Lessons.Warnings, LessonWarning{
				LessonID: lesson.ID, Workspace: lesson.Workspace, Kind: LessonWarningExpired,
				ExpiresAt: lesson.ExpiresAt, Citations: count,
			})
		case !q.Until.Add(LessonNearExpiryWindow).Before(lesson.ExpiresAt):
			report.Lessons.NearExpiry++
			report.Lessons.Warnings = append(report.Lessons.Warnings, LessonWarning{
				LessonID: lesson.ID, Workspace: lesson.Workspace, Kind: LessonWarningNearExpiry,
				ExpiresAt: lesson.ExpiresAt, Citations: count,
			})
		}
		if count == 0 && !lesson.CreatedAt.IsZero() &&
			!q.Until.Before(lesson.CreatedAt.Add(LessonUncitedStaleAfter)) {
			report.Lessons.Uncited++
			report.Lessons.Warnings = append(report.Lessons.Warnings, LessonWarning{
				LessonID: lesson.ID, Workspace: lesson.Workspace, Kind: LessonWarningUncited,
				ExpiresAt: lesson.ExpiresAt, Citations: 0,
			})
		}
	}
	sort.Slice(report.Lessons.Warnings, func(i, j int) bool {
		a, b := report.Lessons.Warnings[i], report.Lessons.Warnings[j]
		if a.Workspace != b.Workspace {
			return a.Workspace < b.Workspace
		}
		if a.LessonID != b.LessonID {
			return a.LessonID < b.LessonID
		}
		return a.Kind < b.Kind
	})

	// Post-merge recurrence: rejection events matching a merged lesson's
	// workspace, role and trigger after the merge.
	type merged struct {
		lessonID, workspace, role, trigger string
		at                                 time.Time
	}
	mergedByKey := map[string]merged{}
	type rejection struct {
		workspace, role, trigger string
		at                       time.Time
	}
	var rejections []rejection
	for _, d := range snapshot.Decisions {
		at := d.OccurredAt.UTC()
		switch d.Kind {
		case "lesson_merged":
			lessonID := stringOutcome(d.Outcome, "lesson_id")
			if lessonID == "" || at.After(q.Until) {
				continue
			}
			info := merged{
				lessonID: lessonID, workspace: stringOutcome(d.Outcome, "workspace"),
				role: stringOutcome(d.Outcome, "role"), trigger: stringOutcome(d.Outcome, "trigger"), at: at,
			}
			key := info.lessonID + "\x00" + info.workspace
			if existing, ok := mergedByKey[key]; !ok || at.After(existing.at) {
				mergedByKey[key] = info
			}
		case "rejection_recorded":
			rejections = append(rejections, rejection{
				workspace: stringOutcome(d.Outcome, "workspace"),
				role:      stringOutcome(d.Outcome, "role"),
				trigger:   stringOutcome(d.Outcome, "trigger"),
				at:        at,
			})
		}
	}
	keys := make([]string, 0, len(mergedByKey))
	for key := range mergedByKey {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		info := mergedByKey[key]
		recurrence := LessonRecurrence{
			LessonID: info.lessonID, Workspace: info.workspace, Role: info.role,
			Trigger: info.trigger, MergedAt: info.at,
		}
		for _, rj := range rejections {
			if rj.workspace != info.workspace || rj.role != info.role || rj.trigger != info.trigger {
				continue
			}
			if !rj.at.After(info.at) || !rj.at.Before(q.Until) {
				continue
			}
			recurrence.Recurrences++
			if recurrence.LastOccurredAt == nil || rj.at.After(*recurrence.LastOccurredAt) {
				at := rj.at
				recurrence.LastOccurredAt = &at
			}
		}
		if recurrence.Recurrences > 0 {
			report.Lessons.RecurrenceEvents += recurrence.Recurrences
			report.Lessons.Recurrences = append(report.Lessons.Recurrences, recurrence)
		}
	}
}
