package httpapi

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/lessonpublish"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

const lessonBranchPrefix = "agentarch/lesson-"

// recordLessonMerged appends a bounded lesson_merged decision when a lesson
// publication pull request merges. The report uses it to count post-merge
// recurrence of the same role and trigger.
func (h *handlers) recordLessonMerged(ctx context.Context, result webhook.PullResult) error {
	if h.deps.Decisions == nil {
		return nil
	}
	fields := lessonPRBodyFields(result.PullRequest.Body)
	workspace := strings.TrimSpace(fields["workspace"])
	if err := lessonpublish.ValidateWorkspace(workspace); err != nil {
		return fmt.Errorf("lesson merge workspace: %w", err)
	}
	role := strings.TrimSpace(fields["role"])
	if role == "" || len([]rune(role)) > 128 {
		return errors.New("lesson merge pull request body has no bounded role")
	}
	trigger := strings.TrimSpace(fields["trigger"])
	if err := lesson.CheckTrigger(trigger); err != nil {
		return fmt.Errorf("lesson merge trigger: %w", err)
	}
	lessonID := strings.TrimSpace(fields["lesson"])
	if err := lesson.CheckID(lessonID); err != nil {
		rejectionID := strings.TrimPrefix(strings.TrimSpace(result.PullRequest.Head.Ref), lessonBranchPrefix)
		derived, deriveErr := lessonpublish.LessonID(rejectionID)
		if deriveErr != nil {
			return fmt.Errorf("lesson merge id: %w", err)
		}
		lessonID = derived
	}
	outcome := map[string]any{
		"lesson_id": lessonID,
		"workspace": workspace,
		"role":      role,
		"trigger":   trigger,
		"pr_number": result.PullRequest.Number,
	}
	_, err := h.deps.Decisions.Append(ctx, ledger.Entry{
		ID:                "lesson_merged:" + strings.ToLower(strings.TrimSpace(result.Repository)) + "#pr-" + strconv.Itoa(result.PullRequest.Number),
		Kind:              "lesson_merged",
		OccurredAt:        result.DecisionTime(),
		PullRequestRepo:   result.Repository,
		PullRequestNumber: int64(result.PullRequest.Number),
		PullRequestURL:    result.PullRequest.HTMLURL,
		Outcome:           outcome,
		Why:               "lesson pull request merged",
		SourceDeliveryID:  result.DeliveryID,
	})
	return err
}

func lessonPRBodyFields(body string) map[string]string {
	out := map[string]string{}
	for _, raw := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "-"))
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		switch key {
		case "workspace", "role", "trigger", "lesson":
			if _, seen := out[key]; !seen {
				out[key] = strings.TrimSpace(value)
			}
		}
	}
	return out
}
