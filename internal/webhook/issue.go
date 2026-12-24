package webhook

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// EventIssues is the GitHub issues webhook event.
	EventIssues = "issues"
	// IssueActionOpened and IssueActionLabeled are the intake actions.
	IssueActionOpened  = "opened"
	IssueActionLabeled = "labeled"
)

// ErrIssueIgnored reports a verified issues delivery the platform does not act
// on (for example an edit or close). It is acknowledged, not failed.
var ErrIssueIgnored = errors.New("webhook: issues event ignored")

// IssuePayload is the subset of GitHub's issues payload the intake reads.
type IssuePayload struct {
	Action string `json:"action"`
	Issue  struct {
		NodeID  string `json:"node_id"`
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
		Labels  []struct {
			Name string `json:"name"`
		} `json:"labels"`
	} `json:"issue"`
	Repository PullRepository `json:"repository"`
	Sender     Actor          `json:"sender"`
}

// IssueResult is one decoded issues delivery.
type IssueResult struct {
	DeliveryID    string
	Action        string
	IssueNodeID   string
	Number        int
	Title         string
	Body          string
	URL           string
	Labels        []string
	Repository    string
	Sender        Actor
	OccurredAt    time.Time
	PayloadDigest string
}

// DecodeIssue reads one verified issues delivery. Actions other than opened
// and labeled return ErrIssueIgnored.
func DecodeIssue(deliveryID string, body []byte, now time.Time) (IssueResult, error) {
	delivery := strings.TrimSpace(deliveryID)
	if delivery == "" {
		return IssueResult{}, errors.New("webhook: delivery id is required")
	}
	var payload IssuePayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return IssueResult{}, fmt.Errorf("webhook: decode payload: %w", err)
	}
	action := strings.TrimSpace(payload.Action)
	if action != IssueActionOpened && action != IssueActionLabeled {
		if action == "" {
			action = "unknown"
		}
		return IssueResult{}, fmt.Errorf("%w: action %q", ErrIssueIgnored, action)
	}
	nodeID := strings.TrimSpace(payload.Issue.NodeID)
	if nodeID == "" {
		return IssueResult{}, errors.New("webhook: issues payload has no issue node id")
	}
	if payload.Issue.Number <= 0 {
		return IssueResult{}, errors.New("webhook: issues payload has no issue number")
	}
	repository := strings.TrimSpace(payload.Repository.FullName)
	if repository == "" {
		return IssueResult{}, errors.New("webhook: issues payload has no repository")
	}
	title := strings.TrimSpace(payload.Issue.Title)
	if title == "" {
		return IssueResult{}, errors.New("webhook: issues payload has no title")
	}
	labels := make([]string, 0, len(payload.Issue.Labels))
	for _, label := range payload.Issue.Labels {
		if name := strings.TrimSpace(label.Name); name != "" {
			labels = append(labels, name)
		}
	}
	sum := sha256.Sum256(body)
	return IssueResult{
		DeliveryID:    delivery,
		Action:        action,
		IssueNodeID:   nodeID,
		Number:        payload.Issue.Number,
		Title:         title,
		Body:          payload.Issue.Body,
		URL:           strings.TrimSpace(payload.Issue.HTMLURL),
		Labels:        labels,
		Repository:    repository,
		Sender:        payload.Sender,
		OccurredAt:    now.UTC(),
		PayloadDigest: hex.EncodeToString(sum[:]),
	}, nil
}
