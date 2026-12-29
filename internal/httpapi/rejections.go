package httpapi

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/rejection"
)

type rejectionListResponse struct {
	Rejections []rejection.Record `json:"rejections"`
}

type rejectionDetail struct {
	Record                rejection.Record          `json:"record"`
	Signal                *rejection.Signal         `json:"signal,omitempty"`
	Outcome               *rejection.Outcome        `json:"outcome,omitempty"`
	Publish               *rejection.PublishOutcome `json:"publish,omitempty"`
	Retire                *rejection.RetireRecord   `json:"retire,omitempty"`
	LessonWorkflowRunning *bool                     `json:"lesson_workflow_running,omitempty"`
	LessonWorkflowError   string                    `json:"lesson_workflow_error,omitempty"`
}

type lessonLifecycleListResponse struct {
	Items []rejection.LessonLifecycle `json:"items"`
}

func parseRejectionListFilter(workspace, source, status, sinceRaw string, limit int) (rejection.ListFilter, error) {
	filter := rejection.ListFilter{
		Workspace: strings.TrimSpace(workspace),
		Source:    strings.TrimSpace(source),
		Status:    strings.TrimSpace(status),
		Limit:     limit,
	}
	if len(filter.Workspace) > 128 {
		return rejection.ListFilter{}, errors.New("workspace must be at most 128 characters")
	}
	if len(filter.Source) > 64 {
		return rejection.ListFilter{}, errors.New("source must be at most 64 characters")
	}
	if len(filter.Status) > 64 {
		return rejection.ListFilter{}, errors.New("status must be at most 64 characters")
	}
	if filter.Limit == 0 {
		filter.Limit = 50
	}
	if filter.Limit < 1 || filter.Limit > 200 {
		return rejection.ListFilter{}, errors.New("limit must be an integer between 1 and 200")
	}
	if raw := strings.TrimSpace(sinceRaw); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return rejection.ListFilter{}, errors.New("since must be an RFC 3339 timestamp")
		}
		filter.Since = parsed.UTC()
	}
	return filter, nil
}

func (h *handlers) listRejectionsFor(ctx context.Context, filter rejection.ListFilter) (rejectionListResponse, error) {
	if h.deps.RejectionReads == nil {
		return rejectionListResponse{}, errors.New("rejection reads are not configured")
	}
	records, err := h.deps.RejectionReads.List(ctx, filter)
	if err != nil {
		return rejectionListResponse{}, err
	}
	if records == nil {
		records = []rejection.Record{}
	}
	return rejectionListResponse{Rejections: records}, nil
}

func (h *handlers) getRejectionFor(ctx context.Context, rejectionID string) (rejectionDetail, error) {
	rejectionID = strings.TrimSpace(rejectionID)
	if rejectionID == "" {
		return rejectionDetail{}, errors.New("rejection_id is required")
	}
	if len(rejectionID) > 128 {
		return rejectionDetail{}, errors.New("rejection_id must be at most 128 characters")
	}
	if h.deps.RejectionReads == nil {
		return rejectionDetail{}, errors.New("rejection reads are not configured")
	}
	record, err := h.deps.RejectionReads.GetRejection(ctx, rejectionID)
	if err != nil {
		return rejectionDetail{}, err
	}
	detail := rejectionDetail{Record: record}
	if signal, err := h.deps.RejectionReads.GetSignal(ctx, rejectionID); err == nil {
		detail.Signal = &signal
	} else if !errors.Is(err, rejection.ErrNotFound) {
		return rejectionDetail{}, err
	}
	if h.deps.LessonWorkflowRunning != nil {
		if running, err := h.deps.LessonWorkflowRunning(ctx, rejectionID); err == nil {
			detail.LessonWorkflowRunning = &running
		} else {
			detail.LessonWorkflowError = err.Error()
		}
	}
	if outcome, err := h.deps.RejectionReads.GetOutcome(ctx, rejectionID); err == nil {
		detail.Outcome = &outcome
	} else if !errors.Is(err, rejection.ErrNotFound) {
		return rejectionDetail{}, err
	}
	if publish, err := h.deps.RejectionReads.GetPublishOutcome(ctx, rejectionID); err == nil {
		detail.Publish = &publish
	} else if !errors.Is(err, rejection.ErrNotFound) {
		return rejectionDetail{}, err
	}
	if retire, err := h.deps.RejectionReads.GetRetire(ctx, rejectionID); err == nil {
		detail.Retire = &retire
	} else if !errors.Is(err, rejection.ErrNotFound) {
		return rejectionDetail{}, err
	}
	return detail, nil
}

func (h *handlers) getRejectionSignalFor(ctx context.Context, rejectionID string) (rejection.Signal, error) {
	rejectionID = strings.TrimSpace(rejectionID)
	if rejectionID == "" {
		return rejection.Signal{}, errors.New("rejection_id is required")
	}
	if len(rejectionID) > 128 {
		return rejection.Signal{}, errors.New("rejection_id must be at most 128 characters")
	}
	if h.deps.RejectionReads == nil {
		return rejection.Signal{}, errors.New("rejection reads are not configured")
	}
	return h.deps.RejectionReads.GetSignal(ctx, rejectionID)
}

func (h *handlers) listLessonLifecycleFor(ctx context.Context, filter rejection.ListFilter) (lessonLifecycleListResponse, error) {
	if h.deps.RejectionReads == nil {
		return lessonLifecycleListResponse{}, errors.New("rejection reads are not configured")
	}
	items, err := h.deps.RejectionReads.ListLifecycle(ctx, filter)
	if err != nil {
		return lessonLifecycleListResponse{}, err
	}
	if items == nil {
		items = []rejection.LessonLifecycle{}
	}
	return lessonLifecycleListResponse{Items: items}, nil
}
