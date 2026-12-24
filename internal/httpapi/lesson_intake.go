package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/credscan"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/prread"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runmeta"
)

// PullRequestReader reads one pull request by number for merged-revert intake.
type PullRequestReader interface {
	PullRequest(ctx context.Context, workspace, repository string, number int) (prread.PullRequest, error)
}

var _ PullRequestReader = (*prread.Client)(nil)

// normalizeIntakeReason flattens a report to one bounded signal line and
// redacts credential-shaped text before it can enter a signal or record.
func normalizeIntakeReason(value string) string {
	value = strings.ReplaceAll(value, "\x00", " ")
	value = credscan.Redact(value)
	return strings.Join(strings.Fields(value), " ")
}

func clipRunes(value string, max int) string {
	if max <= 0 || utf8.RuneCountInString(value) <= max {
		return value
	}
	runes := []rune(value)
	if max == 1 {
		return "…"
	}
	return strings.TrimSpace(string(runes[:max-1])) + "…"
}

func sanitizeActorLabel(value, fallback string) string {
	value = normalizeIntakeReason(value)
	if value == "" {
		value = fallback
	}
	return clipRunes(value, 128)
}

// parsePullRequestURL accepts an http(s) pull request URL and returns its
// owner/repo, number and a query-free canonical URL.
func parsePullRequestURL(raw string) (string, int, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", 0, "", errors.New("pull_request is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil {
		return "", 0, "", errors.New("pull_request must be an http(s) pull request URL")
	}
	segments := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(segments) != 4 || segments[0] == "" || segments[1] == "" ||
		segments[2] != "pull" || segments[3] == "" {
		return "", 0, "", errors.New("pull_request must name owner/repo/pull/<number>")
	}
	number, err := strconv.Atoi(segments[3])
	if err != nil || number <= 0 {
		return "", 0, "", errors.New("pull_request number must be positive")
	}
	repository := segments[0] + "/" + segments[1]
	canonical := parsed.Scheme + "://" + parsed.Host + "/" + repository + "/pull/" + strconv.Itoa(number)
	if credscan.Contains(canonical) {
		return "", 0, "", errors.New("pull_request contains credential-shaped text")
	}
	return repository, number, canonical, nil
}

func intakeKeyHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:8])
}

func decisionActorFor(actor principal.Principal, workspace, login, actorType string, members *factory.MemberDirectory) principal.Principal {
	if !actor.IsZero() {
		return actor
	}
	var directory factory.MemberDirectory
	if members != nil {
		directory = *members
	}
	return principal.Resolve(workspace, login, actorType, directory)
}

func (h *handlers) appendIntakeDecision(
	ctx context.Context,
	signal rejection.Signal,
	meta runmeta.Record,
	repository string,
	pullNumber int,
	pullURL string,
	members *factory.MemberDirectory,
	actor principal.Principal,
	extra map[string]any,
) error {
	if h.deps.Decisions == nil {
		return nil
	}
	outcome := map[string]any{
		"disposition": signal.Disposition,
		"source":      signal.Source,
		"repository":  repository,
	}
	for key, value := range extra {
		outcome[key] = value
	}
	_, err := h.deps.Decisions.Append(ctx, ledger.Entry{
		ID:                "rejection:" + signal.RejectionID + ":" + signal.Action(),
		Kind:              "rejection_recorded",
		OccurredAt:        signal.ReceivedAt.UTC(),
		CardKey:           cardKeyForRecord(meta),
		RunID:             meta.RunID,
		PullRequestRepo:   repository,
		PullRequestNumber: int64(pullNumber),
		PullRequestURL:    pullURL,
		ActorKind:         actor.Kind,
		ActorID:           actor.ID,
		ActorLogin:        actor.Login,
		ActorType:         actor.ActorType,
		ActorResolution:   actor.Resolution,
		Outcome:           outcome,
		Why:               signal.Disposition,
		SourceDeliveryID:  signal.DeliveryID,
		SourceRunID:       meta.RunID,
	})
	return err
}

func pullURLFromParts(repository string, number int, htmlURL string) string {
	if value := strings.TrimSpace(htmlURL); value != "" {
		return value
	}
	if strings.TrimSpace(repository) == "" || number <= 0 {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/pull/%d", strings.TrimSpace(repository), number)
}
