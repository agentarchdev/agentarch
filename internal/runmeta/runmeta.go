// Package runmeta records the durable, non-secret metadata of a coding run.
//
// The record exists so a later pull-request delivery can join a pull request
// back to the run that opened it even after the in-memory run store or the
// Temporal execution has gone. It is a create-only ConfigMap outside the
// workflow: the name is the hash of the run id, so the first write wins and a
// replay is a duplicate rather than a read-then-write race.
//
// The record deliberately carries no key, token, checkout, card body or log.
// It is metadata, not evidence.
package runmeta

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/agentarchdev/agentarch/internal/credscan"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// Object naming and labels. The name is derived from the run id, so the only
// write is a create and a duplicate is AlreadyExists.
const (
	ObjectPrefix   = "agentarch-run-"
	LabelKind      = "agentarch/run"
	LabelKindValue = "metadata"
	// AnnotationID carries the run id the object name hashes.
	AnnotationID = "agentarch/run.id"
	// AnnotationCreatedAt carries the RFC 3339 timestamp the pruner reads.
	AnnotationCreatedAt = "agentarch/run.created-at"
	// DataRecord is the ConfigMap key holding the JSON record.
	DataRecord = "record"
)

// Retention is how long run metadata is kept, matching the default lesson
// expiry.
const Retention = 90 * 24 * time.Hour

// Bounds on the optional plan context. They mirror the leader turn's bounds so
// a value that left the card workflow already fits, and a hand-written record
// cannot grow without limit.
const (
	MaxPlanSummaryChars = 600
	MaxBriefDigestChars = 64
	MaxTurnReasonChars  = 800
	MaxTaskTitles       = 12
	MaxTaskTitleChars   = 120
)

// ErrNotFound reports a run id with no metadata record.
var ErrNotFound = errors.New("runmeta: record not found")

// CardRef names the card a run serves. Provider/Project/Item are the durable
// reference stored at create. URL is optional because run creation happens
// before the card is read: the workflow resolves the card URL, title and body through
// CardReader using these refs and records them on its rejection/evidence
// records; the create path never invents a URL from the refs.
type CardRef struct {
	Provider string `json:"provider,omitempty"`
	Project  string `json:"project,omitempty"`
	Item     string `json:"item,omitempty"`
	URL      string `json:"url,omitempty"`
}

// PullRequestRef is the pull request a verify run targets.
type PullRequestRef struct {
	URL        string `json:"url,omitempty"`
	Number     int    `json:"number,omitempty"`
	Branch     string `json:"branch,omitempty"`
	HeadCommit string `json:"head_commit,omitempty"`
}

// Record is the non-secret metadata of one run.
type Record struct {
	RunID             string              `json:"run_id"`
	Workspace         string              `json:"workspace"`
	Repository        string              `json:"repository,omitempty"`
	Agent             string              `json:"agent,omitempty"`
	Model             string              `json:"model,omitempty"`
	Stage             string              `json:"stage,omitempty"`
	Role              string              `json:"role,omitempty"`
	ClaimID           string              `json:"claim_id,omitempty"`
	Attempt           int                 `json:"attempt,omitempty"`
	Parent            string              `json:"parent,omitempty"`
	CardProvider      string              `json:"card_provider,omitempty"`
	CardProject       string              `json:"card_project,omitempty"`
	CardItem          string              `json:"card_item,omitempty"`
	CardURL           string              `json:"card_url,omitempty"`
	ConfigVersion     string              `json:"config_version,omitempty"`
	Compute           string              `json:"compute,omitempty"`
	TargetRunID       string              `json:"target_run_id,omitempty"`
	TargetCommit      string              `json:"target_commit,omitempty"`
	TargetPullRequest *PullRequestRef     `json:"target_pull_request,omitempty"`
	BudgetUSD         float64             `json:"budget_usd,omitempty"`
	PlanSummary       string              `json:"plan_summary,omitempty"`
	TaskTitles        []string            `json:"task_titles,omitempty"`
	BriefDigest       string              `json:"brief_digest,omitempty"`
	TurnReason        string              `json:"turn_reason,omitempty"`
	RequestedBy       principal.Principal `json:"requested_by,omitzero"`
	// Branch and PRUpdate identify a bounded follow-up run for PR feedback.
	// They are non-secret provenance and keep the follow-up joinable.
	Branch    string    `json:"branch,omitempty"`
	PRUpdate  bool      `json:"pr_update,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Card returns the record's card reference.
func (r Record) Card() CardRef {
	return CardRef{Provider: r.CardProvider, Project: r.CardProject, Item: r.CardItem, URL: r.CardURL}
}

// Validate rejects a record that cannot identify a run or whose bounded fields
// exceed their caps. The record is non-secret by construction: the struct has
// no credential field, and validation refuses credential-shaped values where a
// path or free text could carry one by mistake.
func (r Record) Validate() error {
	if err := checkToken("run_id", r.RunID, 128, true); err != nil {
		return err
	}
	if err := checkToken("workspace", r.Workspace, 128, true); err != nil {
		return err
	}
	for _, field := range []struct {
		name  string
		value string
		max   int
	}{
		{"repository", r.Repository, 256},
		{"agent", r.Agent, 128},
		{"model", r.Model, 256},
		{"stage", r.Stage, 128},
		{"role", r.Role, 128},
		{"claim_id", r.ClaimID, 256},
		{"parent", r.Parent, 256},
		{"card_provider", r.CardProvider, 64},
		{"card_project", r.CardProject, 128},
		{"card_item", r.CardItem, 256},
		{"card_url", r.CardURL, 1024},
		{"config_version", r.ConfigVersion, 256},
		{"compute", r.Compute, 64},
		{"target_run_id", r.TargetRunID, 128},
		{"target_commit", r.TargetCommit, 128},
		{"branch", r.Branch, 256},
	} {
		if err := checkText(field.name, field.value, field.max); err != nil {
			return err
		}
	}
	if strings.TrimSpace(r.Branch) != "" && !runs.ValidRunBranch(r.Branch) {
		return errors.New("runmeta: branch must be an agentarch/run-* branch")
	}
	if r.Attempt < 0 {
		return errors.New("runmeta: attempt must not be negative")
	}
	if r.BudgetUSD < 0 {
		return errors.New("runmeta: budget_usd must not be negative")
	}
	if r.CreatedAt.IsZero() {
		return errors.New("runmeta: created_at is required")
	}
	if err := checkRunes("plan_summary", r.PlanSummary, MaxPlanSummaryChars); err != nil {
		return err
	}
	if err := checkRunes("turn_reason", r.TurnReason, MaxTurnReasonChars); err != nil {
		return err
	}
	if err := checkRunes("brief_digest", r.BriefDigest, MaxBriefDigestChars); err != nil {
		return err
	}
	for _, field := range []struct {
		name  string
		value string
		max   int
	}{
		{"requested_by.kind", r.RequestedBy.Kind, 64},
		{"requested_by.id", r.RequestedBy.ID, 128},
		{"requested_by.login", r.RequestedBy.Login, 128},
		{"requested_by.actor_type", r.RequestedBy.ActorType, 64},
		{"requested_by.resolution", r.RequestedBy.Resolution, 64},
		{"requested_by.email", r.RequestedBy.Email, 254},
		{"requested_by.display_name", r.RequestedBy.DisplayName, 128},
	} {
		if err := checkText(field.name, field.value, field.max); err != nil {
			return err
		}
	}
	if r.TargetPullRequest != nil {
		for _, field := range []struct {
			name  string
			value string
			max   int
		}{
			{"target_pull_request.url", r.TargetPullRequest.URL, 1024},
			{"target_pull_request.branch", r.TargetPullRequest.Branch, 256},
			{"target_pull_request.head_commit", r.TargetPullRequest.HeadCommit, 128},
		} {
			if err := checkText(field.name, field.value, field.max); err != nil {
				return err
			}
		}
		if r.TargetPullRequest.Number < 0 {
			return errors.New("runmeta: target_pull_request.number must not be negative")
		}
	}
	if len(r.TaskTitles) > MaxTaskTitles {
		return fmt.Errorf("runmeta: task_titles has %d entries, at most %d", len(r.TaskTitles), MaxTaskTitles)
	}
	for i, title := range r.TaskTitles {
		if err := checkRunes(fmt.Sprintf("task_titles[%d]", i), title, MaxTaskTitleChars); err != nil {
			return err
		}
	}
	return nil
}

func checkToken(name, value string, max int, required bool) error {
	if required && strings.TrimSpace(value) == "" {
		return fmt.Errorf("runmeta: %s is required", name)
	}
	if err := checkText(name, value, max); err != nil {
		return err
	}
	for _, r := range value {
		if r < 0x21 || r > 0x7e {
			return fmt.Errorf("runmeta: %s contains an invalid character", name)
		}
	}
	return nil
}

func checkText(name, value string, max int) error {
	if strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("runmeta: %s contains a control character", name)
	}
	if utf8.RuneCountInString(value) > max {
		return fmt.Errorf("runmeta: %s is longer than %d characters", name, max)
	}
	if credscan.Contains(value) {
		return fmt.Errorf("runmeta: %s contains credential-shaped text", name)
	}
	return nil
}

func checkRunes(name, value string, max int) error {
	if strings.ContainsAny(value, "\x00") {
		return fmt.Errorf("runmeta: %s contains a control character", name)
	}
	if utf8.RuneCountInString(value) > max {
		return fmt.Errorf("runmeta: %s is longer than %d characters", name, max)
	}
	if credscan.Contains(value) {
		return fmt.Errorf("runmeta: %s contains credential-shaped text", name)
	}
	return nil
}

// Name is the ConfigMap name for one run id.
func Name(runID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(runID)))
	return ObjectPrefix + hex.EncodeToString(sum[:16])
}

// Recorder stores and reads run metadata.
type Recorder interface {
	// Record creates the record and reports whether this call was first. A
	// false result with a nil error is a duplicate.
	Record(ctx context.Context, record Record) (bool, error)
	// Get returns the record for runID, or ErrNotFound.
	Get(ctx context.Context, runID string) (Record, error)
}

// K8s stores run metadata as create-only ConfigMaps.
type K8s struct {
	Client    kubernetes.Interface
	Namespace string
	// Now is the clock used by Prune when no explicit time is supplied. Nil
	// uses time.Now.
	Now func() time.Time
}

var _ Recorder = K8s{}

// Record creates the run's metadata ConfigMap. An existing object means the
// run already has a record, which is a duplicate and not an error.
func (k K8s) Record(ctx context.Context, record Record) (bool, error) {
	if k.Client == nil {
		return false, errors.New("runmeta: recorder has no Kubernetes client")
	}
	record.RunID = strings.TrimSpace(record.RunID)
	record.CreatedAt = record.CreatedAt.UTC()
	if err := record.Validate(); err != nil {
		return false, err
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return false, fmt.Errorf("runmeta: encode record: %w", err)
	}
	object := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      Name(record.RunID),
			Namespace: k.Namespace,
			Labels:    map[string]string{LabelKind: LabelKindValue},
			Annotations: map[string]string{
				AnnotationID:        record.RunID,
				AnnotationCreatedAt: record.CreatedAt.Format(time.RFC3339),
			},
		},
		Data: map[string]string{DataRecord: string(raw)},
	}
	if _, err := k.Client.CoreV1().ConfigMaps(k.Namespace).
		Create(ctx, object, metav1.CreateOptions{}); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("runmeta: create record for run %q: %w", record.RunID, err)
	}
	return true, nil
}

// Get reads the record for runID. A missing record is ErrNotFound.
func (k K8s) Get(ctx context.Context, runID string) (Record, error) {
	if k.Client == nil {
		return Record{}, errors.New("runmeta: recorder has no Kubernetes client")
	}
	id := strings.TrimSpace(runID)
	if id == "" {
		return Record{}, errors.New("runmeta: run id is required")
	}
	object, err := k.Client.CoreV1().ConfigMaps(k.Namespace).
		Get(ctx, Name(id), metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return Record{}, fmt.Errorf("%w: run %q", ErrNotFound, id)
		}
		return Record{}, fmt.Errorf("runmeta: read record for run %q: %w", id, err)
	}
	raw := strings.TrimSpace(object.Data[DataRecord])
	if raw == "" {
		return Record{}, fmt.Errorf("runmeta: record for run %q has no %s key", id, DataRecord)
	}
	var record Record
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return Record{}, fmt.Errorf("runmeta: decode record for run %q: %w", id, err)
	}
	if strings.TrimSpace(record.RunID) == "" || record.RunID != id {
		return Record{}, fmt.Errorf("runmeta: record for run %q has a different run_id", id)
	}
	return record, nil
}

// Delete removes a run's metadata record. It is used only to clean up a run
// whose store record was discarded after a failed start, so a stale join
// record cannot outlive the run it names. A missing record is not an error.
func (k K8s) Delete(ctx context.Context, runID string) error {
	if k.Client == nil {
		return errors.New("runmeta: recorder has no Kubernetes client")
	}
	id := strings.TrimSpace(runID)
	if id == "" {
		return errors.New("runmeta: run id is required")
	}
	if err := k.Client.CoreV1().ConfigMaps(k.Namespace).
		Delete(ctx, Name(id), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("runmeta: delete record for run %q: %w", id, err)
	}
	return nil
}

// Prune deletes records older than Retention. Passing now makes the caller's
// clock explicit; with none, the injected clock (or time.Now) is used. It
// returns the number deleted. Malformed timestamps are left alone rather than
// deleting an object whose age cannot be established.
func (k K8s) Prune(ctx context.Context, now ...time.Time) (int, error) {
	if k.Client == nil {
		return 0, errors.New("runmeta: recorder has no Kubernetes client")
	}
	clock := time.Now
	if k.Now != nil {
		clock = k.Now
	}
	at := clock().UTC()
	if len(now) > 0 {
		at = now[0].UTC()
	}
	cutoff := at.Add(-Retention)
	list, err := k.Client.CoreV1().ConfigMaps(k.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: LabelKind + "=" + LabelKindValue,
	})
	if err != nil {
		return 0, fmt.Errorf("runmeta: list records: %w", err)
	}
	deleted := 0
	for i := range list.Items {
		object := &list.Items[i]
		created, ok := createdFromObject(object)
		if !ok || !created.Before(cutoff) {
			continue
		}
		if err := k.Client.CoreV1().ConfigMaps(k.Namespace).Delete(ctx, object.Name, metav1.DeleteOptions{}); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return deleted, fmt.Errorf("runmeta: prune %s: %w", object.Name, err)
		}
		deleted++
	}
	return deleted, nil
}

func createdFromObject(object *corev1.ConfigMap) (time.Time, bool) {
	if stamp := strings.TrimSpace(object.Annotations[AnnotationCreatedAt]); stamp != "" {
		if parsed, err := time.Parse(time.RFC3339, stamp); err == nil {
			return parsed.UTC(), true
		}
	}
	if raw := strings.TrimSpace(object.Data[DataRecord]); raw != "" {
		var record Record
		if err := json.Unmarshal([]byte(raw), &record); err == nil && !record.CreatedAt.IsZero() {
			return record.CreatedAt.UTC(), true
		}
	}
	if !object.CreationTimestamp.IsZero() {
		return object.CreationTimestamp.UTC(), true
	}
	return time.Time{}, false
}
