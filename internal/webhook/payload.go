package webhook

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
)

// Limitation: the field names below follow GitHub's documented
// `projects_v2_item` event, but no recorded delivery has been observed yet, so
// the mapping is unverified. Two things are the platform's own and must be
// confirmed before this reaches a real installation:
//
//   - ProjectNumber: GitHub's payload names a project node id, while the board
//     route is keyed by project number. Slice 1 accepts an explicit
//     project_number and the route key is that value.
//   - StatusColumn: the column name arrives as either a string or an object
//     with an id and a name. FieldValue accepts both, and the stage policy
//     matches on the name.
//
// Until a real payload is recorded, the acceptance harness posts this shape
// itself, so the check proves the route, the signature, the dedupe, the route
// lookup and the signal — not GitHub's field names.

// Payload is the subset of a `projects_v2_item` webhook the platform reads.
type Payload struct {
	Action         string `json:"action"`
	ProjectNumber  string `json:"project_number"`
	ProjectsV2Item struct {
		NodeID  string `json:"node_id"`
		Content struct {
			NodeID string `json:"node_id"`
		} `json:"content"`
	} `json:"projects_v2_item"`
	Changes struct {
		FieldValue struct {
			FieldName string     `json:"field_name"`
			From      FieldValue `json:"from"`
			To        FieldValue `json:"to"`
		} `json:"field_value"`
	} `json:"changes"`
	Sender struct {
		Login string `json:"login"`
	} `json:"sender"`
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
	project := strings.TrimSpace(payload.ProjectNumber)
	if project == "" {
		return Result{}, errors.New("webhook: project_number is required")
	}
	// The project item is the board's own id, and it is the id a later read or
	// move addresses. content.node_id is the issue or pull request behind the
	// card, which is a different node, so it is only the fallback.
	item := strings.TrimSpace(payload.ProjectsV2Item.NodeID)
	if item == "" {
		item = strings.TrimSpace(payload.ProjectsV2Item.Content.NodeID)
	}
	if item == "" {
		return Result{}, errors.New("webhook: projects_v2_item has no item id")
	}
	if payload.Action != "" && payload.Action != "edited" {
		return Result{}, fmt.Errorf("%w: action %q", ErrNotAColumnChange, payload.Action)
	}
	change := payload.Changes.FieldValue
	if change.FieldName != "" && !strings.EqualFold(change.FieldName, "Status") {
		return Result{}, fmt.Errorf("%w: field %q", ErrNotAColumnChange, change.FieldName)
	}
	if change.To.Name == "" {
		return Result{}, fmt.Errorf("%w: no target column", ErrNotAColumnChange)
	}
	return Result{
		Provider: ProviderGitHub,
		Project:  project,
		Item:     item,
		Event: cardworkflow.CardEvent{
			DeliveryID: delivery,
			Kind:       cardworkflow.EventColumnChanged,
			From:       change.From.Name,
			To:         change.To.Name,
			Actor:      strings.TrimSpace(payload.Sender.Login),
			OccurredAt: now.UTC(),
		},
	}, nil
}

// ErrNotAColumnChange reports a delivery the platform understands but does not
// act on. The handler answers it as accepted and does nothing.
var ErrNotAColumnChange = errors.New("webhook: not a column change")
