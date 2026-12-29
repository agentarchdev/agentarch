package specialist

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Record is one specialist workflow result persisted for a card and/or a pull
// request head. Status is derived from Result and validated on Put.
type Record struct {
	ID                string    `json:"id"`
	Workspace         string    `json:"workspace"`
	Workflow          string    `json:"workflow"`
	WorkflowVersion   string    `json:"workflow_version"`
	Trigger           string    `json:"trigger"`
	TriggerKey        string    `json:"trigger_key"`
	CardKey           string    `json:"card_key,omitempty"`
	Repository        string    `json:"repository,omitempty"`
	PullRequestNumber int       `json:"pull_request_number,omitempty"`
	HeadSHA           string    `json:"head_sha,omitempty"`
	Branch            string    `json:"branch,omitempty"`
	OriginalRunID     string    `json:"original_run_id,omitempty"`
	Status            string    `json:"status"`
	Result            Result    `json:"result"`
	CreatedAt         time.Time `json:"created_at"`
}

// PutResult reports whether Put inserted a new row or found an identical one.
type PutResult struct {
	Record    Record
	Duplicate bool
}

// Store is the read/write result store.
type Store interface {
	Put(ctx context.Context, record Record) (PutResult, error)
	Get(ctx context.Context, id string) (Record, error)
	ListForCard(ctx context.Context, cardKey string, limit int) ([]Record, error)
	ListForHead(ctx context.Context, repository string, pullRequest int, headSHA string) ([]Record, error)
	ListRecent(ctx context.Context, since time.Time, limit int) ([]Record, error)
}

// ResultID is the deterministic id for one workflow trigger on one pinned
// workflow version. Carded triggers also include the card key so two cards at
// the same stage and attempt do not share one immutable result slot.
func ResultID(workspace, workflow, workflowVersion, trigger, triggerKey, cardKey string) string {
	parts := []string{
		strings.TrimSpace(workspace),
		strings.TrimSpace(workflow),
		strings.TrimSpace(workflowVersion),
		strings.TrimSpace(trigger),
		strings.TrimSpace(triggerKey),
	}
	if cardKey = strings.TrimSpace(cardKey); cardKey != "" {
		parts = append(parts, cardKey)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "spec-" + hex.EncodeToString(sum[:])
}

// NormalizeAndValidate trims and normalizes a record in place and returns its
// fail-closed status. A caller-supplied ID must match the derived ID, and a
// caller-supplied status must match the result.
func NormalizeAndValidate(record *Record) (string, error) {
	if record == nil {
		return "", fmt.Errorf("%w: record is required", ErrInvalid)
	}
	record.Workspace = strings.TrimSpace(record.Workspace)
	record.Workflow = strings.TrimSpace(record.Workflow)
	record.WorkflowVersion = strings.TrimSpace(record.WorkflowVersion)
	record.Trigger = strings.TrimSpace(record.Trigger)
	record.TriggerKey = strings.TrimSpace(record.TriggerKey)
	record.CardKey = strings.TrimSpace(record.CardKey)
	record.Repository = strings.ToLower(strings.TrimSpace(record.Repository))
	record.HeadSHA = strings.ToLower(strings.TrimSpace(record.HeadSHA))
	record.Branch = strings.TrimSpace(record.Branch)
	record.OriginalRunID = strings.TrimSpace(record.OriginalRunID)
	for _, field := range []struct {
		name  string
		value string
		max   int
	}{
		{"workspace", record.Workspace, 63},
		{"workflow", record.Workflow, 63},
		{"workflow_version", record.WorkflowVersion, 128},
		{"trigger_key", record.TriggerKey, 256},
		{"card_key", record.CardKey, 512},
		{"repository", record.Repository, 300},
		{"head_sha", record.HeadSHA, 128},
		{"branch", record.Branch, 256},
		{"original_run_id", record.OriginalRunID, 200},
	} {
		if utf8.RuneCountInString(field.value) > field.max {
			return "", fmt.Errorf("%w: %s exceeds %d characters", ErrInvalid, field.name, field.max)
		}
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"workspace", record.Workspace},
		{"workflow", record.Workflow},
		{"workflow_version", record.WorkflowVersion},
		{"trigger_key", record.TriggerKey},
	} {
		if field.value == "" {
			return "", fmt.Errorf("%w: %s is required", ErrInvalid, field.name)
		}
	}
	switch record.Trigger {
	case TriggerColumn, TriggerPullRequest, TriggerSchedule, TriggerManual:
	default:
		return "", fmt.Errorf("%w: trigger must be one of %s, %s, %s or %s",
			ErrInvalid, TriggerColumn, TriggerPullRequest, TriggerSchedule, TriggerManual)
	}
	if record.PullRequestNumber < 0 {
		return "", fmt.Errorf("%w: pull_request_number must not be negative", ErrInvalid)
	}
	if record.PullRequestNumber > 0 {
		if record.Repository == "" || record.HeadSHA == "" {
			return "", fmt.Errorf("%w: repository and head_sha are required with a pull request", ErrInvalid)
		}
	} else if record.HeadSHA != "" && record.Repository == "" {
		return "", fmt.Errorf("%w: repository is required with head_sha", ErrInvalid)
	}
	status, err := record.Result.Validate()
	if err != nil {
		return "", err
	}
	if record.Status != "" && record.Status != status {
		return "", fmt.Errorf("%w: status %q does not match the result (%q)", ErrInvalid, record.Status, status)
	}
	record.Status = status
	wantID := ResultID(record.Workspace, record.Workflow, record.WorkflowVersion, record.Trigger, record.TriggerKey, record.CardKey)
	if record.ID == "" {
		record.ID = wantID
	} else if record.ID != wantID {
		return "", fmt.Errorf("%w: id must be the derived id %q", ErrInvalid, wantID)
	}
	return status, nil
}

// Digest is the stable SHA-256 of a record's immutable content. ID is
// included; CreatedAt is server-assigned and excluded so a retried Put is
// idempotent.
func Digest(record Record) (string, error) {
	payload := struct {
		ID                string `json:"id"`
		Workspace         string `json:"workspace"`
		Workflow          string `json:"workflow"`
		WorkflowVersion   string `json:"workflow_version"`
		Trigger           string `json:"trigger"`
		TriggerKey        string `json:"trigger_key"`
		CardKey           string `json:"card_key,omitempty"`
		Repository        string `json:"repository,omitempty"`
		PullRequestNumber int    `json:"pull_request_number,omitempty"`
		HeadSHA           string `json:"head_sha,omitempty"`
		Branch            string `json:"branch,omitempty"`
		OriginalRunID     string `json:"original_run_id,omitempty"`
		Status            string `json:"status"`
		Result            Result `json:"result"`
	}{
		ID:                record.ID,
		Workspace:         record.Workspace,
		Workflow:          record.Workflow,
		WorkflowVersion:   record.WorkflowVersion,
		Trigger:           record.Trigger,
		TriggerKey:        record.TriggerKey,
		CardKey:           record.CardKey,
		Repository:        record.Repository,
		PullRequestNumber: record.PullRequestNumber,
		HeadSHA:           record.HeadSHA,
		Branch:            record.Branch,
		OriginalRunID:     record.OriginalRunID,
		Status:            record.Status,
		Result:            record.Result,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("specialist: digest result: %w", err)
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}

func cloneRecord(record Record) Record {
	copied := record
	copied.Result.Steps = make([]Step, len(record.Result.Steps))
	for i, step := range record.Result.Steps {
		stepCopy := step
		stepCopy.Findings = append([]Finding(nil), step.Findings...)
		stepCopy.CheckedAndFine = append([]string(nil), step.CheckedAndFine...)
		stepCopy.NotSure = append([]string(nil), step.NotSure...)
		copied.Result.Steps[i] = stepCopy
	}
	return copied
}

type memoryEntry struct {
	record Record
	digest string
}

// MemoryStore is an in-memory result store for tests and local tools.
type MemoryStore struct {
	mu      sync.Mutex
	entries map[string]memoryEntry
	now     func() time.Time
}

// NewMemoryStore returns an empty in-memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{entries: make(map[string]memoryEntry), now: time.Now}
}

// Put inserts a validated record and returns the stored copy. A retry with the
// same immutable content returns the existing record with Duplicate true; a
// different content under the same id returns ErrConflict.
func (s *MemoryStore) Put(ctx context.Context, record Record) (PutResult, error) {
	if err := ctx.Err(); err != nil {
		return PutResult{}, err
	}
	if s == nil {
		return PutResult{}, fmt.Errorf("%w: store is nil", ErrInvalid)
	}
	if _, err := NormalizeAndValidate(&record); err != nil {
		return PutResult{}, err
	}
	digest, err := Digest(record)
	if err != nil {
		return PutResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]memoryEntry)
	}
	if existing, ok := s.entries[record.ID]; ok {
		if existing.digest != digest {
			return PutResult{}, ErrConflict
		}
		return PutResult{Record: cloneRecord(existing.record), Duplicate: true}, nil
	}
	if record.CreatedAt.IsZero() {
		record.CreatedAt = s.now().UTC()
	} else {
		record.CreatedAt = record.CreatedAt.UTC()
	}
	s.entries[record.ID] = memoryEntry{record: cloneRecord(record), digest: digest}
	return PutResult{Record: cloneRecord(record)}, nil
}

// Get returns one stored record by id.
func (s *MemoryStore) Get(ctx context.Context, id string) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return Record{}, fmt.Errorf("%w: id is required", ErrInvalid)
	}
	if s == nil {
		return Record{}, ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[id]
	if !ok {
		return Record{}, ErrNotFound
	}
	return cloneRecord(entry.record), nil
}

// ListForCard returns records for one card, newest first.
func (s *MemoryStore) ListForCard(ctx context.Context, cardKey string, limit int) ([]Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cardKey = strings.TrimSpace(cardKey)
	if cardKey == "" {
		return nil, fmt.Errorf("%w: card key is required", ErrInvalid)
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var records []Record
	for _, entry := range s.entries {
		if entry.record.CardKey == cardKey {
			records = append(records, cloneRecord(entry.record))
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if !records[i].CreatedAt.Equal(records[j].CreatedAt) {
			return records[i].CreatedAt.After(records[j].CreatedAt)
		}
		return records[i].ID < records[j].ID
	})
	if len(records) > limit {
		records = records[:limit]
	}
	return records, nil
}

// ListRecent returns records created at or after since, newest first.
func (s *MemoryStore) ListRecent(ctx context.Context, since time.Time, limit int) ([]Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	if s == nil {
		return nil, nil
	}
	since = since.UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	var records []Record
	for _, entry := range s.entries {
		if !entry.record.CreatedAt.Before(since) {
			records = append(records, cloneRecord(entry.record))
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if !records[i].CreatedAt.Equal(records[j].CreatedAt) {
			return records[i].CreatedAt.After(records[j].CreatedAt)
		}
		return records[i].ID < records[j].ID
	})
	if len(records) > limit {
		records = records[:limit]
	}
	return records, nil
}

// ListForHead returns records for one repository, pull request and head,
// ordered by workflow then newest first.
func (s *MemoryStore) ListForHead(ctx context.Context, repository string, pullRequest int, headSHA string) ([]Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	repository = strings.ToLower(strings.TrimSpace(repository))
	headSHA = strings.ToLower(strings.TrimSpace(headSHA))
	if repository == "" || pullRequest <= 0 || headSHA == "" {
		return nil, fmt.Errorf("%w: repository, pull request and head are required", ErrInvalid)
	}
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var records []Record
	for _, entry := range s.entries {
		if entry.record.Repository == repository &&
			entry.record.PullRequestNumber == pullRequest &&
			entry.record.HeadSHA == headSHA {
			records = append(records, cloneRecord(entry.record))
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].Workflow != records[j].Workflow {
			return records[i].Workflow < records[j].Workflow
		}
		if !records[i].CreatedAt.Equal(records[j].CreatedAt) {
			return records[i].CreatedAt.After(records[j].CreatedAt)
		}
		return records[i].ID < records[j].ID
	})
	return records, nil
}
