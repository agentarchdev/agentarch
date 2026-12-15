// Package ledger is the append-only decision history of the control plane.
package ledger

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Errors returned by the ledger store.
var (
	ErrConflict = errors.New("ledger: entry id already exists with different content")
	ErrInvalid  = errors.New("ledger: invalid entry or filter")
)

// Entry is one immutable decision record. RecordedAt is assigned by the server
// and is excluded from the content digest.
type Entry struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	RecordedAt time.Time `json:"recorded_at"`
	OccurredAt time.Time `json:"occurred_at"`

	CardKey      string `json:"card_key,omitempty"`
	CardProvider string `json:"card_provider,omitempty"`
	CardProject  string `json:"card_project,omitempty"`
	CardItem     string `json:"card_item,omitempty"`

	RunID string `json:"run_id,omitempty"`

	PullRequestRepo   string `json:"pull_request_repo,omitempty"`
	PullRequestNumber int64  `json:"pull_request_number,omitempty"`
	PullRequestURL    string `json:"pull_request_url,omitempty"`

	ActorKind       string `json:"actor_kind,omitempty"`
	ActorID         string `json:"actor_id,omitempty"`
	ActorLogin      string `json:"actor_login,omitempty"`
	ActorType       string `json:"actor_type,omitempty"`
	ActorResolution string `json:"actor_resolution,omitempty"`

	Outcome any    `json:"outcome,omitempty"`
	Why     string `json:"why,omitempty"`
	Options any    `json:"options,omitempty"`

	SourceDeliveryID string `json:"source_delivery_id,omitempty"`
	SourceRunID      string `json:"source_run_id,omitempty"`
	SourceTurnID     string `json:"source_turn_id,omitempty"`

	Digest string `json:"-"`
}

// AppendResult reports whether Append inserted a new row or found an
// identical existing one.
type AppendResult struct {
	Entry     Entry
	Duplicate bool
}

// Filter selects one ledger view and one page.
type Filter struct {
	CardKey           string
	RunID             string
	PullRequestRepo   string
	PullRequestNumber int64
	Limit             int
	Cursor            string
}

// Cursor identifies the last entry of a page.
type Cursor struct {
	RecordedAt time.Time `json:"t"`
	ID         string    `json:"id"`
}

// EncodeCursor turns a cursor into the opaque query parameter value.
func EncodeCursor(c Cursor) string {
	if c.RecordedAt.IsZero() || c.ID == "" {
		return ""
	}
	body, err := json.Marshal(Cursor{RecordedAt: c.RecordedAt.UTC(), ID: c.ID})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(body)
}

// DecodeCursor parses a cursor produced by EncodeCursor.
func DecodeCursor(raw string) (Cursor, error) {
	if strings.TrimSpace(raw) == "" {
		return Cursor{}, nil
	}
	body, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return Cursor{}, fmt.Errorf("%w: malformed cursor", ErrInvalid)
	}
	var c Cursor
	if err := json.Unmarshal(body, &c); err != nil || c.RecordedAt.IsZero() || c.ID == "" {
		return Cursor{}, fmt.Errorf("%w: invalid cursor", ErrInvalid)
	}
	return c, nil
}

// Digest is the stable SHA-256 of an entry's immutable content. It deliberately
// excludes ID and the server-assigned RecordedAt.
func Digest(entry Entry) (string, error) {
	payload := struct {
		Kind              string    `json:"kind"`
		OccurredAt        time.Time `json:"occurred_at"`
		CardKey           string    `json:"card_key,omitempty"`
		CardProvider      string    `json:"card_provider,omitempty"`
		CardProject       string    `json:"card_project,omitempty"`
		CardItem          string    `json:"card_item,omitempty"`
		RunID             string    `json:"run_id,omitempty"`
		PullRequestRepo   string    `json:"pull_request_repo,omitempty"`
		PullRequestNumber int64     `json:"pull_request_number,omitempty"`
		PullRequestURL    string    `json:"pull_request_url,omitempty"`
		ActorKind         string    `json:"actor_kind,omitempty"`
		ActorID           string    `json:"actor_id,omitempty"`
		ActorLogin        string    `json:"actor_login,omitempty"`
		ActorType         string    `json:"actor_type,omitempty"`
		ActorResolution   string    `json:"actor_resolution,omitempty"`
		Outcome           any       `json:"outcome,omitempty"`
		Why               string    `json:"why,omitempty"`
		Options           any       `json:"options,omitempty"`
		SourceDeliveryID  string    `json:"source_delivery_id,omitempty"`
		SourceRunID       string    `json:"source_run_id,omitempty"`
		SourceTurnID      string    `json:"source_turn_id,omitempty"`
	}{
		Kind:              entry.Kind,
		OccurredAt:        entry.OccurredAt.UTC(),
		CardKey:           entry.CardKey,
		CardProvider:      entry.CardProvider,
		CardProject:       entry.CardProject,
		CardItem:          entry.CardItem,
		RunID:             entry.RunID,
		PullRequestRepo:   entry.PullRequestRepo,
		PullRequestNumber: entry.PullRequestNumber,
		PullRequestURL:    entry.PullRequestURL,
		ActorKind:         entry.ActorKind,
		ActorID:           entry.ActorID,
		ActorLogin:        entry.ActorLogin,
		ActorType:         entry.ActorType,
		ActorResolution:   entry.ActorResolution,
		Outcome:           entry.Outcome,
		Why:               entry.Why,
		Options:           entry.Options,
		SourceDeliveryID:  entry.SourceDeliveryID,
		SourceRunID:       entry.SourceRunID,
		SourceTurnID:      entry.SourceTurnID,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("digest entry: %w", err)
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}
