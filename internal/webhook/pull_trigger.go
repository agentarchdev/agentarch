package webhook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// ErrPullTriggerIgnored reports a verified pull_request delivery whose action
// is not one a specialist workflow trigger acts on.
var ErrPullTriggerIgnored = errors.New("webhook: pull_request trigger action ignored")

// PullTrigger is the bounded pull_request delivery a specialist workflow
// trigger reads. Unlike PullResult (the lesson/rejection path) it accepts the
// opened, synchronize, reopened and ready_for_review actions.
type PullTrigger struct {
	Event       string
	Action      string
	DeliveryID  string
	Repository  string
	PullRequest PullRequest
	Sender      Actor
	ReceivedAt  time.Time
}

// DecodePullTrigger reads one pull_request delivery for specialist workflow
// triggers. A malformed payload is an error; an action outside the bounded set
// returns ErrPullTriggerIgnored.
func DecodePullTrigger(event, deliveryID string, body []byte, now time.Time) (PullTrigger, error) {
	event = strings.TrimSpace(event)
	delivery := strings.TrimSpace(deliveryID)
	if event != EventPullRequest {
		return PullTrigger{}, fmt.Errorf("%w: %q", ErrNotPullEvent, event)
	}
	if delivery == "" {
		return PullTrigger{}, errors.New("webhook: delivery id is required")
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return PullTrigger{}, errors.New("webhook: pull request payload is empty")
	}
	var payload PullPayload
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&payload); err != nil {
		return PullTrigger{}, fmt.Errorf("webhook: decode pull request payload: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return PullTrigger{}, errors.New("webhook: pull request payload must contain exactly one JSON object")
	}
	action := strings.ToLower(strings.TrimSpace(payload.Action))
	if action == "" {
		return PullTrigger{}, errors.New("webhook: pull request payload has no action")
	}
	if !AllowedPullRequestTriggerActions[action] {
		return PullTrigger{}, fmt.Errorf("%w: action %q", ErrPullTriggerIgnored, action)
	}
	if payload.PullRequest == nil {
		return PullTrigger{}, errors.New("webhook: pull request payload has no pull_request")
	}
	pull := *payload.PullRequest
	if pull.Number <= 0 {
		return PullTrigger{}, errors.New("webhook: pull_request has no number")
	}
	repository := strings.TrimSpace(pull.Base.Repo.FullName)
	if repository == "" {
		repository = strings.TrimSpace(payload.Repository.FullName)
	}
	if repository == "" {
		return PullTrigger{}, errors.New("webhook: pull request names no repository")
	}
	headSHA := strings.TrimSpace(pull.Head.SHA)
	if headSHA == "" {
		return PullTrigger{}, errors.New("webhook: pull_request has no head commit")
	}
	return PullTrigger{
		Event:       event,
		Action:      action,
		DeliveryID:  delivery,
		Repository:  repository,
		PullRequest: pull,
		Sender:      payload.Sender,
		ReceivedAt:  now.UTC(),
	}, nil
}

// AllowedPullRequestTriggerActions is the bounded action vocabulary a
// specialist pull_request trigger can select.
var AllowedPullRequestTriggerActions = map[string]bool{
	"opened": true, "synchronize": true, "reopened": true, "ready_for_review": true,
}
