package webhook

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
)

// The field names below were confirmed against a recorded GitHub delivery on
// 2026-12-12 (see testdata/projects_v2_item.edited.json). Two of them are not
// where the first reading of the documentation put them:
//
//   - The project number is not a top-level field. GitHub sends it inside the
//     change: changes.field_value.project_number, as a JSON number. A top-level
//     project_number is still accepted for hand-written payloads, but a real
//     delivery only carries the nested one.
//   - The issue behind a card is content_node_id, a sibling of the item's
//     node_id, not an object. It is never used as the item: a later board read
//     or move addresses the item node, and the two are different nodes.
//
// The delivery also carries changes.field_value.field_name ("Status"), the
// option ids GitHub calls from.id and to.id, and sender.login, all of which are
// read here.

// Payload is the subset of a `projects_v2_item` webhook the platform reads.
type Payload struct {
	Action         string `json:"action"`
	ProjectNumber  string `json:"project_number"`
	ProjectsV2Item struct {
		NodeID        string `json:"node_id"`
		ContentNodeID string `json:"content_node_id"`
		Content       struct {
			NodeID string `json:"node_id"`
		} `json:"content"`
	} `json:"projects_v2_item"`
	Changes struct {
		FieldValue struct {
			FieldName     string        `json:"field_name"`
			ProjectNumber NumericString `json:"project_number"`
			From          FieldValue    `json:"from"`
			To            FieldValue    `json:"to"`
		} `json:"field_value"`
	} `json:"changes"`
	Sender struct {
		Login string `json:"login"`
		// Type says what the sender is: User, Bot, Organization or Mannequin.
		// A gate needs it, because a login cannot tell a person from a GitHub
		// App's bot user, and a bot that crosses a gate by default is not a
		// gate.
		Type   string        `json:"type"`
		ID     NumericString `json:"id"`
		NodeID string        `json:"node_id"`
	} `json:"sender"`
}

// NumericString is an id GitHub sends as a JSON number in one place and as a
// string in another. The digits are kept as they arrived: an id is compared,
// never computed with.
type NumericString string

// UnmarshalJSON accepts a JSON number or a JSON string and rejects anything
// else, so a shape change fails loudly instead of decoding to zero.
func (n *NumericString) UnmarshalJSON(raw []byte) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	text := trimmed
	if strings.HasPrefix(trimmed, `"`) {
		var quoted string
		if err := json.Unmarshal(raw, &quoted); err != nil {
			return err
		}
		text = quoted
	} else {
		var number json.Number
		if err := json.Unmarshal(raw, &number); err != nil {
			return err
		}
		text = number.String()
	}
	*n = NumericString(strings.TrimSpace(text))
	return nil
}

// FieldValue is a single-select option as a webhook reports it: a bare name or
// an object with an id and a name.
type FieldValue struct {
	ID   string
	Name string
}

// UnmarshalJSON accepts both shapes GitHub uses.
func (v *FieldValue) UnmarshalJSON(raw []byte) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var name string
		if err := json.Unmarshal(raw, &name); err != nil {
			return err
		}
		v.Name = strings.TrimSpace(name)
		return nil
	}
	var object struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &object); err != nil {
		return err
	}
	v.ID = strings.TrimSpace(object.ID)
	v.Name = strings.TrimSpace(object.Name)
	return nil
}

// Result is one decoded delivery: the routing key and the typed event.
type Result struct {
	// Provider names the tracker, so one route table can hold several.
	Provider string
	// Project is the board the event belongs to.
	Project string
	// Item is the project item the event is about.
	Item string
	// CardKey is the mapped card key, when the handler resolved one through
	// the issue mapping.
	CardKey string
	// Event is what the card workflow receives.
	Event cardworkflow.CardEvent
}

// Decoder turns a verified body into a Result. A body it does not understand
// is an error the handler answers as a no-op.
type Decoder interface {
	Decode(deliveryID string, body []byte, now time.Time) (Result, error)
}

// GitHub decodes a `projects_v2_item` delivery.
type GitHub struct{}

// Provider is the value the board route table is keyed by.
const ProviderGitHub = "github"

// Decode reads one delivery. The event is a column change when the action is
// `edited` and the changed field is the status field; every other delivery is
// not a column change and returns ErrNotAColumnChange.
func (GitHub) Decode(deliveryID string, body []byte, now time.Time) (Result, error) {
	delivery := strings.TrimSpace(deliveryID)
	if delivery == "" {
		return Result{}, errors.New("webhook: delivery id is required")
	}
	var payload Payload
	if err := json.Unmarshal(body, &payload); err != nil {
		return Result{}, fmt.Errorf("webhook: decode payload: %w", err)
	}
	// The action is read before anything else, because a delivery that is not a
	// column change need not carry a project at all: GitHub's `created` and
	// `deleted` items name no project number, and answering them as malformed
	// marks a healthy hook as failing in the repository's delivery log. The
	// handler treats this sentinel as accepted-and-ignored.
	if payload.Action != "" && payload.Action != "edited" {
		return Result{}, fmt.Errorf("%w: action %q", ErrNotAColumnChange, payload.Action)
	}
	// A real delivery names the project only inside the change; the top-level
	// field is for hand-written payloads.
	project := strings.TrimSpace(payload.ProjectNumber)
	if project == "" {
		project = strings.TrimSpace(string(payload.Changes.FieldValue.ProjectNumber))
	}
	if project == "" {
		return Result{}, errors.New("webhook: the delivery names no project number")
	}
	// The project item is the board's own id, and it is the id a later read or
	// move addresses. content.node_id is the issue or pull request behind the
	// card, which is a different node, so it is only the fallback for a payload
	// that carries no item id at all.
	item := strings.TrimSpace(payload.ProjectsV2Item.NodeID)
	if item == "" {
		item = strings.TrimSpace(payload.ProjectsV2Item.Content.NodeID)
	}
	if item == "" {
		return Result{}, errors.New("webhook: projects_v2_item has no item id")
	}
	change := payload.Changes.FieldValue
	if change.FieldName != "" && !strings.EqualFold(change.FieldName, "Status") {
		return Result{}, fmt.Errorf("%w: field %q", ErrNotAColumnChange, change.FieldName)
	}
	if change.To.Name == "" {
		return Result{}, fmt.Errorf("%w: no target column", ErrNotAColumnChange)
	}
	contentNodeID := strings.TrimSpace(payload.ProjectsV2Item.ContentNodeID)
	if contentNodeID == "" {
		contentNodeID = strings.TrimSpace(payload.ProjectsV2Item.Content.NodeID)
	}
	action := strings.TrimSpace(payload.Action)
	if action == "" {
		action = "edited"
	}
	sum := sha256.Sum256(body)
	return Result{
		Provider: ProviderGitHub,
		Project:  project,
		Item:     item,
		Event: cardworkflow.CardEvent{
			DeliveryID:    delivery,
			Kind:          cardworkflow.EventColumnChanged,
			From:          change.From.Name,
			To:            change.To.Name,
			Actor:         strings.TrimSpace(payload.Sender.Login),
			ActorType:     strings.TrimSpace(payload.Sender.Type),
			OccurredAt:    now.UTC(),
			ActorID:       strings.TrimSpace(string(payload.Sender.ID)),
			ActorNodeID:   strings.TrimSpace(payload.Sender.NodeID),
			ContentNodeID: contentNodeID,
			Event:         EventProjectsV2Item,
			Action:        action,
			PayloadDigest: hex.EncodeToString(sum[:]),
		},
	}, nil
}

// ErrNotAColumnChange reports a delivery the platform understands but does not
// act on. The handler answers it as accepted and does nothing.
var ErrNotAColumnChange = errors.New("webhook: not a column change")

// ErrIssueCommentIgnored reports an issue_comment action the platform does
// not act on. Like ErrNotAColumnChange it is acknowledged, not failed.
var ErrIssueCommentIgnored = errors.New("webhook: issue comment event ignored")

// IssueCommentPayload is the subset of an `issue_comment` webhook the platform
// reads. The shape is synthetic until a live delivery confirms it.
type IssueCommentPayload struct {
	Action string `json:"action"`
	Issue  struct {
		NodeID string        `json:"node_id"`
		Number NumericString `json:"number"`
	} `json:"issue"`
	Comment struct {
		ID      NumericString `json:"id"`
		NodeID  string        `json:"node_id"`
		Body    string        `json:"body"`
		HTMLURL string        `json:"html_url"`
	} `json:"comment"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Sender struct {
		Login  string        `json:"login"`
		Type   string        `json:"type"`
		ID     NumericString `json:"id"`
		NodeID string        `json:"node_id"`
	} `json:"sender"`
}

// DecodeIssueComment decodes one signed issue_comment delivery. A non-created
// action returns ErrIssueCommentIgnored; missing required ids are a malformed
// delivery and return an error the handler answers with 400.
func DecodeIssueComment(deliveryID string, body []byte, now time.Time) (Result, error) {
	delivery := strings.TrimSpace(deliveryID)
	if delivery == "" {
		return Result{}, errors.New("webhook: delivery id is required")
	}
	var payload IssueCommentPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return Result{}, fmt.Errorf("webhook: decode payload: %w", err)
	}
	action := strings.TrimSpace(payload.Action)
	if action != "created" {
		if action == "" {
			action = "unknown"
		}
		return Result{}, fmt.Errorf("%w: action %q", ErrIssueCommentIgnored, action)
	}
	issueNodeID := strings.TrimSpace(payload.Issue.NodeID)
	if issueNodeID == "" {
		return Result{}, errors.New("webhook: issue_comment has no issue node id")
	}
	commentID := strings.TrimSpace(string(payload.Comment.ID))
	if commentID == "" {
		return Result{}, errors.New("webhook: issue_comment has no comment id")
	}
	repository := strings.TrimSpace(payload.Repository.FullName)
	if repository == "" {
		return Result{}, errors.New("webhook: issue_comment has no repository")
	}
	login := strings.TrimSpace(payload.Sender.Login)
	actorType := strings.TrimSpace(payload.Sender.Type)
	if login == "" || actorType == "" {
		return Result{}, errors.New("webhook: issue_comment has no sender login or type")
	}
	sum := sha256.Sum256(body)
	return Result{
		Provider: ProviderGitHub,
		Event: cardworkflow.CardEvent{
			DeliveryID:    delivery,
			Kind:          cardworkflow.EventIssueComment,
			Actor:         login,
			ActorType:     actorType,
			OccurredAt:    now.UTC(),
			ActorID:       strings.TrimSpace(string(payload.Sender.ID)),
			ActorNodeID:   strings.TrimSpace(payload.Sender.NodeID),
			ContentNodeID: issueNodeID,
			Event:         EventIssueComment,
			Action:        action,
			PayloadDigest: hex.EncodeToString(sum[:]),
			IssueNodeID:   issueNodeID,
			Repository:    repository,
			CommentID:     commentID,
			CommentBody:   payload.Comment.Body,
		},
	}, nil
}
