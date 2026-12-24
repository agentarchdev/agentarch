package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runmeta"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

type productionFailureRequest struct {
	Reason      string `json:"reason"`
	PullRequest string `json:"pull_request"`
}

type productionFailureAccepted struct {
	RejectionID string `json:"rejection_id"`
	RunID       string `json:"run_id"`
}

// reportProductionFailure records one bounded human-reported production
// failure against a run and starts the existing lesson workflow. It is
// idempotent per Idempotency-Key and never creates a run or changes a card.
func (h *handlers) reportProductionFailure(w http.ResponseWriter, r *http.Request) {
	deps := h.deps
	idempotencyKey := r.Header.Get("Idempotency-Key")
	if idempotencyKey == "" || len(idempotencyKey) > maxHeaderVal {
		writeProblem(w, r, http.StatusUnprocessableEntity,
			"Idempotency-Key header is required and must be at most 255 characters")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, "request body could not be read")
		return
	}
	if len(body) > maxBodyBytes {
		writeProblem(w, r, http.StatusUnprocessableEntity, "request body exceeds 1 MiB")
		return
	}
	var req productionFailureRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeProblem(w, r, http.StatusUnprocessableEntity, "request body must contain exactly one JSON object")
		return
	}
	reason := normalizeIntakeReason(req.Reason)
	if reason == "" {
		writeProblem(w, r, http.StatusUnprocessableEntity, "reason is required")
		return
	}
	if utf8.RuneCountInString(reason) > rejection.MaxReasonChars {
		writeProblem(w, r, http.StatusUnprocessableEntity,
			fmt.Sprintf("reason must be at most %d characters", rejection.MaxReasonChars))
		return
	}
	parsedRepo, pullNumber, pullURL, err := parsePullRequestURL(req.PullRequest)
	if err != nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	caller := requestPrincipal(r)
	if !caller.IsZero() && caller.Kind != principal.KindUser && caller.Kind != principal.KindMember {
		writeProblem(w, r, http.StatusForbidden, "production failure reports require a user bearer token")
		return
	}
	runID := strings.TrimSpace(r.PathValue("run_id"))
	if runID == "" {
		writeProblem(w, r, http.StatusUnprocessableEntity, "run id is required")
		return
	}
	if deps.RunMeta == nil || deps.Rejections == nil || deps.LessonStarter == nil || deps.Factory == nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "production failure intake is not configured")
		return
	}
	meta, err := deps.RunMeta.Get(r.Context(), runID)
	if errors.Is(err, runmeta.ErrNotFound) {
		writeProblem(w, r, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		if deps.Logger != nil {
			deps.Logger.Error("read run metadata failed", "run_id", runID, "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not read the run metadata")
		return
	}
	if meta.RunID == "" {
		meta.RunID = runID
	}
	if strings.TrimSpace(meta.Workspace) == "" {
		writeProblem(w, r, http.StatusInternalServerError, "the run metadata has no workspace")
		return
	}
	repository := strings.TrimSpace(meta.Repository)
	if repository != "" && !strings.EqualFold(repository, parsedRepo) {
		writeProblem(w, r, http.StatusUnprocessableEntity,
			"pull_request repository does not match the run repository")
		return
	}
	if repository == "" {
		repository = parsedRepo
	}
	snapshot, err := deps.Factory.Current(r.Context(), meta.Workspace)
	if err != nil {
		if errors.Is(err, factory.ErrNotConfigured) {
			writeProblem(w, r, http.StatusUnprocessableEntity, "workspace configuration is not available")
			return
		}
		if deps.Logger != nil {
			deps.Logger.Error("read workspace snapshot failed", "workspace", meta.Workspace, "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not read the workspace configuration")
		return
	}
	if snapshot.Workspace != "" && snapshot.Workspace != meta.Workspace {
		writeProblem(w, r, http.StatusConflict, "workspace snapshot belongs to another workspace")
		return
	}
	reviewer := caller.Login
	if strings.TrimSpace(reviewer) == "" {
		reviewer = caller.ID
	}
	reviewer = sanitizeActorLabel(reviewer, "api-user")
	eventKey := fmt.Sprintf("%s#run-%s#incident-%s",
		strings.ToLower(repository), meta.RunID, intakeKeyHash(idempotencyKey))
	now := time.Now().UTC()
	signal := rejection.Signal{
		RejectionID:      rejection.ID(rejection.SourceProduction, eventKey),
		Source:           rejection.SourceProduction,
		ProviderEventKey: eventKey,
		DeliveryID:       "production-" + rejection.ID(rejection.SourceProduction, eventKey),
		Workspace:        meta.Workspace,
		RunID:            meta.RunID,
		Repository:       repository,
		PullRequest:      pullNumber,
		PullRequestURL:   pullURL,
		Reviewer:         reviewer,
		ReceivedAt:       now,
		Disposition:      rejection.DispositionProductionFailed,
		Reason:           reason,
	}
	if err := signal.Validate(); err != nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, "invalid production failure report")
		return
	}
	created, err := deps.Rejections.RecordSignal(r.Context(), signal)
	if err != nil {
		if deps.Logger != nil {
			deps.Logger.Error("record production failure signal failed", "run_id", meta.RunID, "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not record the production failure")
		return
	}
	if !created {
		if reader, ok := deps.Rejections.(interface {
			GetSignal(ctx context.Context, identifier string) (rejection.Signal, error)
		}); ok {
			existing, getErr := reader.GetSignal(r.Context(), signal.RejectionID)
			if getErr == nil {
				if existing.Reason != signal.Reason || existing.PullRequest != signal.PullRequest ||
					existing.PullRequestURL != signal.PullRequestURL ||
					!strings.EqualFold(existing.Repository, signal.Repository) {
					writeProblem(w, r, http.StatusConflict,
						"Idempotency-Key was already used with a different production failure report")
					return
				}
				signal = existing
			} else if !errors.Is(getErr, rejection.ErrNotFound) {
				if deps.Logger != nil {
					deps.Logger.Error("read existing production failure signal failed",
						"run_id", meta.RunID, "error", getErr)
				}
				writeProblem(w, r, http.StatusInternalServerError, "could not verify the production failure")
				return
			}
		}
	}
	actor := decisionActorFor(caller, meta.Workspace, reviewer, principal.ActorUser, snapshot.Members)
	if err := h.appendIntakeDecision(r.Context(), signal, meta, repository,
		pullNumber, pullURL, snapshot.Members, actor, map[string]any{
			"kind":      "production_failure",
			"workspace": meta.Workspace,
			"role":      resolveRole(meta, snapshot),
			"agent":     meta.Agent,
			"trigger":   rejection.TriggerProductionFailed,
		}); err != nil {
		if deps.Logger != nil {
			deps.Logger.Error("record production failure decision failed", "run_id", meta.RunID, "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not record the production failure decision")
		return
	}
	if resolveRole(meta, snapshot) == "" {
		if writer, ok := deps.Rejections.(rejectionRecordWriter); ok {
			result := webhook.PullResult{
				Provider:   webhook.ProviderGitHub,
				Event:      webhook.EventPullRequest,
				Repository: repository,
				PullRequest: webhook.PullRequest{
					Number:  pullNumber,
					HTMLURL: pullURL,
				},
				Sender:     webhook.Actor{Login: reviewer, Type: principal.ActorUser},
				ReceivedAt: signal.ReceivedAt,
			}
			cardURL := h.resolveUnresolvedCardURL(r.Context(), meta, signal.RejectionID)
			record := buildRoleUnresolvedRecord(result, webhook.PullClassification{}, meta, signal, cardURL)
			if _, err := writer.RecordRejection(r.Context(), record); err != nil {
				if deps.Logger != nil {
					deps.Logger.Error("record production role-unresolved rejection failed",
						"run_id", meta.RunID, "error", err)
				}
				writeProblem(w, r, http.StatusInternalServerError, "could not record the production failure")
				return
			}
		}
		writeJSON(w, http.StatusAccepted, productionFailureAccepted{
			RejectionID: signal.RejectionID, RunID: meta.RunID,
		})
		return
	}
	if err := deps.LessonStarter.StartLesson(r.Context(), signal.RejectionID); err != nil {
		if deps.Logger != nil {
			deps.Logger.Error("start production lesson workflow failed", "run_id", meta.RunID, "error", err)
		}
		writeProblem(w, r, http.StatusInternalServerError, "could not start the production lesson workflow")
		return
	}
	writeJSON(w, http.StatusAccepted, productionFailureAccepted{
		RejectionID: signal.RejectionID, RunID: meta.RunID,
	})
}
