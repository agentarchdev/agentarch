package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/credscan"
	"github.com/agentarchdev/agentarch/internal/delivery"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/webhook"
)

const (
	maxIntakeTitleRunes = 300
	maxIntakeBodyRunes  = 8000
	maxIntakeURLRunes   = 1024
	maxSignalBodyBytes  = 64 << 10
)

// CardCreatorResolver resolves one workspace's board card creator.
type CardCreatorResolver func(ctx context.Context, workspace string) (board.CardCreator, error)

type intakeReader interface {
	GetIntake(ctx context.Context, deliveryID string) (delivery.Intake, bool, error)
}

type issueIntakeAccepted struct {
	Workspace string `json:"workspace"`
	Project   string `json:"project"`
	Item      string `json:"item"`
	Issue     string `json:"issue"`
	URL       string `json:"url,omitempty"`
	Created   bool   `json:"created"`
}

// handleIssueDelivery turns an opened/labeled GitHub issue into one card in
// the workspace's configured intake stage.
func (h *handlers) handleIssueDelivery(w http.ResponseWriter, r *http.Request, body []byte, _ string) {
	deps := h.deps
	deliveryID := strings.TrimSpace(r.Header.Get(webhook.DeliveryHeader))
	if deliveryID == "" {
		writeProblem(w, r, http.StatusBadRequest, "the delivery id header is required")
		return
	}
	result, err := webhook.DecodeIssue(deliveryID, body, time.Now())
	if err != nil {
		if errors.Is(err, webhook.ErrIssueIgnored) {
			writeAccepted(w)
			return
		}
		writeProblem(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if !webhook.IsHuman(result.Sender) {
		writeProblem(w, r, http.StatusForbidden, "issue intake requires a human sender")
		return
	}
	if utf8.RuneCountInString(result.Title) > maxIntakeTitleRunes {
		writeProblem(w, r, http.StatusUnprocessableEntity, fmt.Sprintf("issue title must be at most %d characters", maxIntakeTitleRunes))
		return
	}
	if utf8.RuneCountInString(result.Body) > maxIntakeBodyRunes {
		writeProblem(w, r, http.StatusUnprocessableEntity, fmt.Sprintf("issue body must be at most %d characters", maxIntakeBodyRunes))
		return
	}
	if len([]rune(result.URL)) > maxIntakeURLRunes {
		writeProblem(w, r, http.StatusUnprocessableEntity, "issue url exceeds the bound")
		return
	}
	workspace := workspaceForRepository(deps.Repositories, result.Repository)
	if workspace == "" || deps.Factory == nil {
		writeAccepted(w)
		return
	}
	snapshot, err := deps.Factory.Current(r.Context(), workspace)
	if err != nil {
		if errors.Is(err, factory.ErrNotConfigured) {
			writeAccepted(w)
			return
		}
		h.hookError(r, "read workspace snapshot for issue intake failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not read the workspace configuration")
		return
	}
	settings := snapshot.Settings.Intake
	if settings == nil || settings.Issues == nil {
		writeAccepted(w)
		return
	}
	if !issueHasIntakeLabel(result.Labels, settings.Issues.Labels) {
		writeAccepted(w)
		return
	}
	if snapshot.Settings.Board == nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, "workspace has no board mapping for intake")
		return
	}
	recordID := "issue:" + result.DeliveryID
	if h.intakeAlreadyHandled(w, r, recordID, result.PayloadDigest) {
		return
	}
	creator, ok := h.intakeCreator(w, r, workspace)
	if !ok {
		return
	}
	stage := strings.TrimSpace(settings.Issues.Stage)
	draft := board.CardDraft{
		Board: strings.TrimSpace(snapshot.Settings.Board.ProjectNumber), Repository: result.Repository,
		Column: stage, Title: cleanIntakeText(result.Title), Body: cleanIntakeText(result.Body),
		ExistingIssue: &board.IssueRef{ID: result.IssueNodeID, Number: result.Number, URL: result.URL},
	}
	created, err := creator.EnsureIssueCard(r.Context(), draft)
	if err != nil {
		h.hookError(r, "ensure issue card failed", err)
		writeProblem(w, r, http.StatusBadGateway, "could not create the card on the board")
		return
	}
	if created.Column != stage {
		writeJSON(w, http.StatusAccepted, issueIntakeAccepted{
			Workspace: workspace, Project: draft.Board, Item: created.Ref.Item,
			Issue: created.Issue.URL, URL: result.URL, Created: false,
		})
		return
	}
	entry, ok := deps.BoardRoutes.Lookup(webhook.ProviderGitHub, draft.Board)
	if !ok || entry.Squad == nil || deps.CardStarter == nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "the card workflow is not configured")
		return
	}
	card := cardworkflow.CardRef{Workspace: workspace, Project: draft.Board, Item: created.Ref.Item}
	event := cardworkflow.CardEvent{
		DeliveryID: recordID, Kind: cardworkflow.EventIntake, To: stage,
		Actor: result.Sender.Login, ActorType: result.Sender.Type, OccurredAt: result.OccurredAt,
		ContentNodeID: created.Issue.ID, Event: webhook.EventIssues, Action: result.Action,
		PayloadDigest: result.PayloadDigest,
		Principal:     principal.Resolve(workspace, result.Sender.Login, result.Sender.Type, entry.Members),
	}
	if err := deps.CardStarter.SignalWithStart(r.Context(), entry.CardInput(card), event); err != nil {
		h.hookError(r, "signal issue card workflow failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not wake the card")
		return
	}
	if err := h.recordIntake(r.Context(), delivery.Intake{
		DeliveryID: recordID, Provider: webhook.ProviderGitHub, Event: webhook.EventIssues,
		Action:        result.Action,
		Sender:        delivery.Sender{Login: result.Sender.Login, Type: result.Sender.Type, ID: fmt.Sprint(result.Sender.ID)},
		Principal:     event.Principal,
		Card:          delivery.CardTarget{Workspace: workspace, Provider: webhook.ProviderGitHub, Project: draft.Board, Item: created.Ref.Item},
		PayloadDigest: result.PayloadDigest, ReceivedAt: result.OccurredAt, Outcome: "card_created",
	}); err != nil {
		h.hookError(r, "record issue intake failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not record the intake")
		return
	}
	writeJSON(w, http.StatusAccepted, issueIntakeAccepted{
		Workspace: workspace, Project: draft.Board, Item: created.Ref.Item,
		Issue: created.Issue.URL, URL: result.URL, Created: created.Created,
	})
}

type signalRequest struct {
	Workspace  string `json:"workspace,omitempty"`
	Repository string `json:"repository"`
	Title      string `json:"title"`
	Body       string `json:"body,omitempty"`
	URL        string `json:"url,omitempty"`
	Source     string `json:"source,omitempty"`
}

// signalIntake accepts a signed generic alert/support signal and creates one
// card through the same card creator and workflow path as issue intake.
func (h *handlers) signalIntake(w http.ResponseWriter, r *http.Request) {
	deps := h.deps
	if len(deps.SignalSecret) == 0 {
		writeProblem(w, r, http.StatusServiceUnavailable, "signal intake is not configured")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxSignalBodyBytes+1))
	if err != nil {
		writeProblem(w, r, http.StatusBadRequest, "request body could not be read")
		return
	}
	if len(body) > maxSignalBodyBytes {
		writeProblem(w, r, http.StatusUnprocessableEntity, "request body exceeds 64 KiB")
		return
	}
	if err := webhook.Verify(deps.SignalSecret, r.Header.Get(webhook.SignatureHeader), body); err != nil {
		writeProblem(w, r, http.StatusUnauthorized, "the signal signature does not match the body")
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 255 {
		writeProblem(w, r, http.StatusUnprocessableEntity, "Idempotency-Key header is required and must be at most 255 characters")
		return
	}
	var req signalRequest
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
	repository := strings.TrimSpace(req.Repository)
	parts := strings.Split(repository, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		writeProblem(w, r, http.StatusUnprocessableEntity, "repository is required and must be owner/name")
		return
	}
	workspace := strings.TrimSpace(req.Workspace)
	if workspace == "" {
		workspace = workspaceForRepository(deps.Repositories, repository)
	}
	if workspace == "" || !workspaceAllowsRepository(deps.Repositories, workspace, repository) {
		writeProblem(w, r, http.StatusUnprocessableEntity, "repository is not allowed for a configured workspace")
		return
	}
	title := cleanIntakeText(req.Title)
	if title == "" {
		writeProblem(w, r, http.StatusUnprocessableEntity, "title is required")
		return
	}
	if utf8.RuneCountInString(req.Title) > maxIntakeTitleRunes {
		writeProblem(w, r, http.StatusUnprocessableEntity, fmt.Sprintf("title must be at most %d characters", maxIntakeTitleRunes))
		return
	}
	if utf8.RuneCountInString(req.Body) > maxIntakeBodyRunes {
		writeProblem(w, r, http.StatusUnprocessableEntity, fmt.Sprintf("body must be at most %d characters", maxIntakeBodyRunes))
		return
	}
	if utf8.RuneCountInString(req.URL) > maxIntakeURLRunes {
		writeProblem(w, r, http.StatusUnprocessableEntity, "url exceeds the bound")
		return
	}
	if req.URL != "" {
		parsed, err := url.Parse(req.URL)
		if err != nil || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			writeProblem(w, r, http.StatusUnprocessableEntity, "url must be an http(s) URL without credentials")
			return
		}
	}
	source := clipRunes(normalizeIntakeReason(req.Source), 100)
	if deps.Factory == nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "signal intake is not configured")
		return
	}
	snapshot, err := deps.Factory.Current(r.Context(), workspace)
	if err != nil {
		if errors.Is(err, factory.ErrNotConfigured) {
			writeProblem(w, r, http.StatusUnprocessableEntity, "workspace configuration is not available")
			return
		}
		h.hookError(r, "read workspace snapshot for signal intake failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not read the workspace configuration")
		return
	}
	settings := snapshot.Settings.Intake
	if settings == nil || settings.Signal == nil || strings.TrimSpace(settings.Signal.Stage) == "" {
		writeProblem(w, r, http.StatusUnprocessableEntity, "workspace has not enabled signal intake")
		return
	}
	if snapshot.Settings.Board == nil || strings.TrimSpace(snapshot.Settings.Board.ProjectNumber) == "" {
		writeProblem(w, r, http.StatusUnprocessableEntity, "workspace has no board mapping for intake")
		return
	}
	digestRaw := sha256.Sum256(body)
	digest := hex.EncodeToString(digestRaw[:])
	recordID := "signal:" + key
	if h.intakeAlreadyHandled(w, r, recordID, digest) {
		return
	}
	creator, ok := h.intakeCreator(w, r, workspace)
	if !ok {
		return
	}
	project := strings.TrimSpace(snapshot.Settings.Board.ProjectNumber)
	stage := strings.TrimSpace(settings.Signal.Stage)
	marker := "Intake-Key: " + intakeKeyHash(key)
	cardBody := cleanIntakeText(req.Body)
	if source != "" {
		cardBody = "Source: " + source + "\n\n" + cardBody
	}
	if cleanURL := normalizeIntakeReason(req.URL); cleanURL != "" {
		cardBody = strings.TrimSpace(cardBody) + "\n\nSignal-URL: " + cleanURL
	}
	if utf8.RuneCountInString(cardBody) > maxIntakeBodyRunes+500 {
		cardBody = clipRunes(cardBody, maxIntakeBodyRunes+500)
	}
	created, err := creator.EnsureIssueCard(r.Context(), board.CardDraft{
		Board: project, Repository: repository, Column: stage, Title: title, Body: cardBody, Marker: marker,
	})
	if err != nil {
		h.hookError(r, "ensure signal card failed", err)
		writeProblem(w, r, http.StatusBadGateway, "could not create the card on the board")
		return
	}
	if created.Column != stage {
		writeProblem(w, r, http.StatusConflict, "the card already exists in another column")
		return
	}
	entry, ok := deps.BoardRoutes.Lookup(webhook.ProviderGitHub, project)
	if !ok || entry.Squad == nil || deps.CardStarter == nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "the card workflow is not configured")
		return
	}
	card := cardworkflow.CardRef{Workspace: workspace, Project: project, Item: created.Ref.Item}
	sender := principal.System("signal-intake")
	event := cardworkflow.CardEvent{
		DeliveryID: recordID, Kind: cardworkflow.EventIntake, To: stage,
		Actor: "signal-intake", ActorType: "Bot", OccurredAt: time.Now().UTC(),
		ContentNodeID: created.Issue.ID, Event: "signal", Action: "received",
		PayloadDigest: digest, Principal: sender,
	}
	if err := deps.CardStarter.SignalWithStart(r.Context(), entry.CardInput(card), event); err != nil {
		h.hookError(r, "signal card workflow failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not wake the card")
		return
	}
	if err := h.recordIntake(r.Context(), delivery.Intake{
		DeliveryID: recordID, Provider: "signal", Event: "signal", Action: "received",
		Sender: delivery.Sender{Login: "signal-intake", Type: "Bot"}, Principal: sender,
		Card:          delivery.CardTarget{Workspace: workspace, Provider: webhook.ProviderGitHub, Project: project, Item: created.Ref.Item},
		PayloadDigest: digest, ReceivedAt: event.OccurredAt, Outcome: "card_created",
	}); err != nil {
		h.hookError(r, "record signal intake failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not record the intake")
		return
	}
	writeJSON(w, http.StatusAccepted, issueIntakeAccepted{
		Workspace: workspace, Project: project, Item: created.Ref.Item,
		Issue: created.Issue.URL, URL: req.URL, Created: created.Created,
	})
}

func (h *handlers) intakeAlreadyHandled(w http.ResponseWriter, r *http.Request, recordID, digest string) bool {
	deps := h.deps
	if deps.Deliveries == nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "intake delivery tracking is not configured")
		return true
	}
	handled, err := deps.Deliveries.Handled(r.Context(), recordID)
	if err != nil {
		h.hookError(r, "read intake delivery record failed", err)
		writeProblem(w, r, http.StatusInternalServerError, "could not read the intake record")
		return true
	}
	if !handled {
		return false
	}
	if reader, ok := deps.Deliveries.(intakeReader); ok {
		existing, found, err := reader.GetIntake(r.Context(), recordID)
		if err != nil {
			h.hookError(r, "read existing intake record failed", err)
			writeProblem(w, r, http.StatusInternalServerError, "could not verify the intake record")
			return true
		}
		if found && existing.PayloadDigest != "" && existing.PayloadDigest != digest {
			writeProblem(w, r, http.StatusConflict, "Idempotency-Key was already used with a different intake body")
			return true
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "duplicate"})
	return true
}

func (h *handlers) recordIntake(ctx context.Context, intake delivery.Intake) error {
	if h.deps.Deliveries == nil {
		return errors.New("delivery recorder is not configured")
	}
	_, err := h.deps.Deliveries.RecordIntake(ctx, intake)
	return err
}

func (h *handlers) intakeCreator(w http.ResponseWriter, r *http.Request, workspace string) (board.CardCreator, bool) {
	if h.deps.IntakeCards == nil {
		writeProblem(w, r, http.StatusServiceUnavailable, "card creation is not configured")
		return nil, false
	}
	creator, err := h.deps.IntakeCards(r.Context(), workspace)
	if err != nil {
		h.hookError(r, "resolve card creator failed", err)
		writeProblem(w, r, http.StatusServiceUnavailable, "could not resolve the workspace board")
		return nil, false
	}
	return creator, true
}

func issueHasIntakeLabel(labels, configured []string) bool {
	for _, wanted := range configured {
		for _, label := range labels {
			if strings.EqualFold(strings.TrimSpace(label), strings.TrimSpace(wanted)) {
				return true
			}
		}
	}
	return false
}

func workspaceAllowsRepository(repositories map[string][]string, workspace, repository string) bool {
	for _, candidate := range repositories[workspace] {
		if strings.EqualFold(strings.TrimSpace(candidate), strings.TrimSpace(repository)) {
			return true
		}
	}
	return false
}

func cleanIntakeText(value string) string {
	value = strings.ReplaceAll(value, "\x00", " ")
	return strings.TrimSpace(credscan.Redact(value))
}

// revertFixCard creates the optional fix card for a merged revert. It returns
// false when the workspace has not enabled revert intake.
func (h *handlers) revertFixCard(
	ctx context.Context, workspace, repository string, snapshot factory.Snapshot,
	targetPRNumber int, targetTitle, targetURL, revertURL, reason, eventKey string,
) (created bool, err error) {
	settings := snapshot.Settings.Intake
	if settings == nil || settings.Revert == nil || strings.TrimSpace(settings.Revert.Stage) == "" {
		return false, nil
	}
	if snapshot.Settings.Board == nil || strings.TrimSpace(snapshot.Settings.Board.ProjectNumber) == "" {
		return false, errors.New("revert intake requires a board mapping")
	}
	creator, err := h.resolveIntakeCreator(ctx, workspace)
	if err != nil {
		return false, err
	}
	project := strings.TrimSpace(snapshot.Settings.Board.ProjectNumber)
	stage := strings.TrimSpace(settings.Revert.Stage)
	title := clipRunes("Revert fix: "+normalizeIntakeReason(targetTitle), maxIntakeTitleRunes)
	if strings.TrimSpace(title) == "Revert fix:" || title == "" {
		title = fmt.Sprintf("Revert fix: pull request #%d", targetPRNumber)
	}
	body := normalizeIntakeReason(reason) + "\n\nOriginal pull request: " + targetURL + "\nRevert pull request: " + revertURL
	body = clipRunes(body, maxIntakeBodyRunes)
	marker := "Revert-Key: " + intakeKeyHash(eventKey)
	result, err := creator.EnsureIssueCard(ctx, board.CardDraft{
		Board: project, Repository: repository, Column: stage, Title: title, Body: body, Marker: marker,
	})
	if err != nil {
		return false, err
	}
	if result.Column != stage {
		return false, nil
	}
	entry, ok := h.deps.BoardRoutes.Lookup(webhook.ProviderGitHub, project)
	if !ok || entry.Squad == nil || h.deps.CardStarter == nil {
		return false, errors.New("the card workflow is not configured")
	}
	card := cardworkflow.CardRef{Workspace: workspace, Project: project, Item: result.Ref.Item}
	event := cardworkflow.CardEvent{
		DeliveryID: "revert-fix:" + intakeKeyHash(eventKey), Kind: cardworkflow.EventIntake, To: stage,
		Actor: "revert-intake", ActorType: "Bot", OccurredAt: time.Now().UTC(),
		ContentNodeID: result.Issue.ID, Event: "revert_fix", Action: "created",
		PayloadDigest: intakeKeyHash(eventKey), Principal: principal.System("revert-intake"),
	}
	if err := h.deps.CardStarter.SignalWithStart(ctx, entry.CardInput(card), event); err != nil {
		return false, err
	}
	return true, nil
}

func (h *handlers) resolveIntakeCreator(ctx context.Context, workspace string) (board.CardCreator, error) {
	if h.deps.IntakeCards == nil {
		return nil, errors.New("card creation is not configured")
	}
	return h.deps.IntakeCards(ctx, workspace)
}
