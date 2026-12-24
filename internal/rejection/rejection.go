// Package rejection holds the durable records of the lesson loop.
//
// A pull-request rejection is captured as a create-only signal ConfigMap by
// the webhook handler. A later workflow turns the signal into an immutable
// rejection record and an outcome record. All three use the same conventions:
// a ConfigMap in the control-plane namespace, named from a deterministic hash,
// labelled agentarch/rejection, and carrying its creation time as an
// annotation so a best-effort pruner can delete records older than 90 days.
//
// Records carry no tokens, keys, checkout, pod log or raw transcript.
package rejection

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
)

// Object naming. Every kind has its own prefix; the suffix is the first 16
// bytes of a SHA-256 digest so an object name is bounded and a create is the
// only write.
const (
	SignalPrefix  = "agentarch-rejection-signal-"
	RecordPrefix  = "agentarch-rejection-"
	OutcomePrefix = "agentarch-lessonturn-"
	PublishPrefix = "agentarch-lessonpublish-"
	RetirePrefix  = "agentarch-lessonretire-"

	LabelKind    = "agentarch/rejection"
	LabelSignal  = "signal"
	LabelRecord  = "record"
	LabelOutcome = "outcome"
	LabelPublish = "publish"
	LabelRetire  = "retire"

	// AnnotationID carries the rejection id (or, on a signal, the event key
	// the object name hashes as well).
	AnnotationID = "agentarch/rejection.id"
	// AnnotationKind names the record kind so acceptance cleanup and readers
	// can select one family by label and annotation.
	AnnotationKind = "agentarch/rejection.kind"
	// AnnotationCreatedAt is the RFC 3339 timestamp the pruner reads.
	AnnotationCreatedAt = "agentarch/rejection.created-at"

	// DataRecord is the ConfigMap key holding the JSON value.
	DataRecord = "record"
)

// Retention is the record lifetime, matching the default lesson expiry.
const Retention = 90 * 24 * time.Hour

// MaxReasonChars bounds a rejection reason.
const MaxReasonChars = 4000

// MaxURLChars bounds URL fields on signals, records and evidence.
const MaxURLChars = 1024

// MaxCandidateJSONBytes bounds the encoded candidate object on a turn outcome.
const MaxCandidateJSONBytes = 16 * 1024

// ErrNotFound reports a missing signal, record or outcome.
var ErrNotFound = errors.New("rejection: record not found")

// Sources and triggers.
const (
	SourcePullRequestReview = "pull_request_review"
	SourcePullRequest       = "pull_request"
	SourcePullRequestMerged = "pull_request_merged"
	SourceBoardReview       = "board_review"
	SourceVerify            = "verify"
	SourceRevert            = "revert"
	SourceProduction        = "production"

	TriggerPRChangesRequested = "pr_changes_requested"
	TriggerPRClosedUnmerged   = "pr_closed_unmerged"
	TriggerPRMerged           = "pr_merged"
	TriggerApprovalRejected   = "approval_rejected"
	TriggerBoardRework        = "board_rework"
	TriggerVerifyFailed       = "verify_failed"
	TriggerPRReverted         = "pr_reverted"
	TriggerProductionFailed   = "production_failed"
)

// Signal dispositions.
const (
	DispositionReviewChangesRequested = "review_changes_requested"
	DispositionPRClosedUnmerged       = "pr_closed_unmerged"
	DispositionPRMerged               = "pr_merged"
	DispositionReviewDismissed        = "review_dismissed"
	DispositionBoardReview            = "board_review"
	DispositionVerifyFailed           = "verify_failed"
	DispositionPRReverted             = "pr_reverted"
	DispositionProductionFailed       = "production_failed"
	DispositionStale                  = "stale"
)

// Signal actions scope the create-only signal key. A submitted and a dismissed
// review of the same repository review share the rejection id but get distinct
// signal keys, so both events can be stored without one blocking the other.
const (
	SignalActionSubmitted = "submitted"
	SignalActionDismissed = "dismissed"
	SignalActionClosed    = "closed"
	SignalActionMerged    = "merged"
	SignalActionReverted  = "reverted"
	SignalActionReported  = "reported"
	SignalActionStale     = "stale"
)

// Rejection record statuses.
const (
	StatusRecorded       = "recorded"
	StatusReasonless     = "reasonless"
	StatusStale          = "stale"
	StatusDismissed      = "dismissed"
	StatusRoleUnresolved = "role_unresolved"
	StatusRetired        = "retired"
	// StatusReasonUnavailable records a rejection whose reason could not be
	// read from GitHub (for example a 403 or an unavailable API). The platform
	// records it conservatively and proposes no lesson; it never invents a
	// reason from the diff or card.
	StatusReasonUnavailable = "reason_unavailable"
	// StatusPinnedConfigMissing records a rejection whose pinned configuration
	// snapshot was pruned or missing. Evidence never falls back to current
	// configuration, so the record is kept and no lesson is proposed.
	StatusPinnedConfigMissing = "pinned_config_missing"
	// StatusEvidenceUnavailable records a rejection whose card or diff read
	// failed before a complete evidence bundle could be assembled.
	StatusEvidenceUnavailable = "evidence_unavailable"
)

// Turn outcome statuses.
const (
	OutcomeNoop      = "noop"
	OutcomeCandidate = "candidate"
	OutcomeRejected  = "rejected"
	OutcomeFailed    = "failed"
)

// Publish outcome statuses and modes.
const (
	PublishStatusPublished   = "published"
	PublishStatusAlreadyOpen = "already_open"
	PublishStatusRejected    = "rejected"
	PublishStatusFailed      = "failed"

	PublishModeCreated    = "created"
	PublishModeReaffirmed = "reaffirmed"
	PublishModeSuperseded = "superseded"
)

// Retirement record statuses.
const (
	RetireStatusRetired     = "retired"
	RetireStatusNoCandidate = "no_candidate"
	RetireStatusFailed      = "failed"
)

// EventKey is the canonical identity string hashed for a rejection: the
// provider event source plus the stable provider event key. The provider event
// key includes the canonical repository full name (for example
// "owner/repo#review-456" or "owner/repo#pr-123") so the same review id or PR
// number in two repositories cannot collide. A submitted and dismissed review
// of the same repository review share it, which is what lets a dismissal
// locate the candidate a review created.
func EventKey(source, providerEventKey string) string {
	return strings.TrimSpace(source) + ":" + strings.TrimSpace(providerEventKey)
}

// ID returns the deterministic rejection id: "R-" plus uppercase hex of the
// first 16 bytes of sha256(source + ":" + provider event key). Sixteen bytes
// is 32 characters, short enough for a branch suffix and long enough that two
// events do not collide.
func ID(source, providerEventKey string) string {
	sum := sha256.Sum256([]byte(EventKey(source, providerEventKey)))
	return "R-" + strings.ToUpper(hex.EncodeToString(sum[:16]))
}

// RejectionID is an alias for ID.
func RejectionID(source, providerEventKey string) string { return ID(source, providerEventKey) }

// SignalKey returns the action-scoped key hashed for a signal ConfigMap. The
// event key remains the rejection identity shared by actions; the action keeps
// a submitted and a dismissed signal for the same review distinct.
func SignalKey(eventKey, action string) string {
	action = strings.TrimSpace(action)
	if action == "" {
		return strings.TrimSpace(eventKey)
	}
	return strings.TrimSpace(eventKey) + ":" + action
}

// ActionForDisposition maps a signal disposition to its action scope.
//
// Stale reviews get their own action scope. A redelivery whose classification
// changed from current to stale (or back) shares the rejection id with the
// other action but must not collide with its create-only signal: the two are
// separate provider facts, and treating stale as submitted turned a legitimate
// redelivery into a 500 conflict.
func ActionForDisposition(disposition string) string {
	switch disposition {
	case DispositionReviewDismissed:
		return SignalActionDismissed
	case DispositionPRClosedUnmerged:
		return SignalActionClosed
	case DispositionPRMerged:
		return SignalActionMerged
	case DispositionPRReverted:
		return SignalActionReverted
	case DispositionProductionFailed:
		return SignalActionReported
	case DispositionStale:
		return SignalActionStale
	default:
		return SignalActionSubmitted
	}
}

// SignalName is the ConfigMap name for a signal keyed by EventKey(source, key)
// and, when given, its action scope.
func SignalName(source, providerEventKey string, action ...string) string {
	key := EventKey(source, providerEventKey)
	if len(action) > 0 {
		key = SignalKey(key, action[0])
	}
	return SignalNameFromKey(key)
}

// SignalNameFromKey is the ConfigMap name for an already-composed event key.
func SignalNameFromKey(eventKey string) string {
	return SignalPrefix + hash16(strings.TrimSpace(eventKey))
}

// RecordName is the ConfigMap name for a rejection record.
func RecordName(rejectionID string) string {
	return RecordPrefix + hash16(strings.TrimSpace(rejectionID))
}

// OutcomeName is the ConfigMap name for a turn outcome.
func OutcomeName(rejectionID string) string {
	return OutcomePrefix + hash16(strings.TrimSpace(rejectionID))
}

// PublishName is the ConfigMap name for a publish outcome.
func PublishName(rejectionID string) string {
	return PublishPrefix + hash16(strings.TrimSpace(rejectionID))
}

// RetireName is the ConfigMap name for a retire record.
func RetireName(rejectionID string) string {
	return RetirePrefix + hash16(strings.TrimSpace(rejectionID))
}

func hash16(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:16])
}

// Signal is the durable idempotency guard written by the pull hook handler
// before a lesson workflow starts.
type Signal struct {
	RejectionID      string    `json:"rejection_id"`
	Source           string    `json:"source"`
	ProviderEventKey string    `json:"provider_event_key"`
	DeliveryID       string    `json:"delivery_id"`
	Workspace        string    `json:"workspace"`
	RunID            string    `json:"run_id"`
	Repository       string    `json:"repository"`
	PullRequest      int       `json:"pull_request"`
	PullRequestURL   string    `json:"pull_request_url,omitempty"`
	ReviewID         int64     `json:"review_id,omitempty"`
	CommentID        int64     `json:"comment_id,omitempty"`
	Reviewer         string    `json:"reviewer"`
	ReceivedAt       time.Time `json:"received_at"`
	Disposition      string    `json:"disposition"`
	// Reason is the bounded review/failure reason carried by board-review and
	// verify-failure signals. GitHub PR-review sources read the reason from
	// the pull request instead and leave this empty.
	Reason string `json:"reason,omitempty"`
}

// EventKey is the shared rejection identity (source plus repository-scoped
// provider event key).
func (s Signal) EventKey() string { return EventKey(s.Source, s.ProviderEventKey) }

// Action returns the signal's action scope derived from its disposition.
func (s Signal) Action() string { return ActionForDisposition(s.Disposition) }

// SignalKey is the action-scoped identity the signal ConfigMap name hashes.
func (s Signal) SignalKey() string { return SignalKey(s.EventKey(), s.Action()) }

// ConfigMapName is the deterministic ConfigMap name for this signal.
func (s Signal) ConfigMapName() string { return SignalNameFromKey(s.SignalKey()) }

// Validate rejects a signal that cannot name its run or event.
func (s Signal) Validate() error {
	if err := required("rejection_id", s.RejectionID); err != nil {
		return err
	}
	if err := required("source", s.Source); err != nil {
		return err
	}
	if err := required("provider_event_key", s.ProviderEventKey); err != nil {
		return err
	}
	if !validSource(s.Source) {
		return fmt.Errorf("rejection: invalid source %q", s.Source)
	}
	if s.RejectionID != ID(s.Source, s.ProviderEventKey) {
		return fmt.Errorf("rejection: rejection_id %q does not match its event identity", s.RejectionID)
	}
	if err := required("delivery_id", s.DeliveryID); err != nil {
		return err
	}
	if err := required("workspace", s.Workspace); err != nil {
		return err
	}
	if err := required("run_id", s.RunID); err != nil {
		return err
	}
	if err := required("repository", s.Repository); err != nil {
		return err
	}
	if err := required("reviewer", s.Reviewer); err != nil {
		return err
	}
	if s.PullRequest <= 0 {
		return errors.New("rejection: pull_request is required")
	}
	if s.ReceivedAt.IsZero() {
		return errors.New("rejection: received_at is required")
	}
	if !validDisposition(s.Disposition) {
		return fmt.Errorf("rejection: invalid disposition %q", s.Disposition)
	}
	for _, f := range []struct{ name, value string }{
		{"rejection_id", s.RejectionID}, {"source", s.Source},
		{"provider_event_key", s.ProviderEventKey},
		{"run_id", s.RunID}, {"workspace", s.Workspace}, {"repository", s.Repository},
		{"reviewer", s.Reviewer}, {"delivery_id", s.DeliveryID}, {"pull_request_url", s.PullRequestURL},
		{"reason", s.Reason},
	} {
		max := 1024
		if f.name == "rejection_id" {
			max = 128
		} else if f.name == "source" {
			max = 64
		} else if f.name == "provider_event_key" {
			max = 512
		} else if f.name == "reason" {
			max = MaxReasonChars
		}
		if err := boundedLine(f.name, f.value, max); err != nil {
			return err
		}
	}
	if s.ReviewID < 0 || s.CommentID < 0 {
		return errors.New("rejection: review and comment ids must not be negative")
	}
	return nil
}

// Record is the immutable rejection record a lesson workflow writes before it
// assembles evidence or calls a model.
type Record struct {
	ID             string    `json:"id"`
	Workspace      string    `json:"workspace"`
	Source         string    `json:"source"`
	Trigger        string    `json:"trigger"`
	Status         string    `json:"status"`
	RunID          string    `json:"run_id"`
	ClaimID        string    `json:"claim_id,omitempty"`
	Stage          string    `json:"stage,omitempty"`
	Role           string    `json:"role,omitempty"`
	Card           string    `json:"card,omitempty"`
	PullRequest    string    `json:"pull_request,omitempty"`
	ReviewID       int64     `json:"review_id,omitempty"`
	ReviewURL      string    `json:"review_url,omitempty"`
	CommentID      int64     `json:"comment_id,omitempty"`
	CommentURL     string    `json:"comment_url,omitempty"`
	DeliveryID     string    `json:"delivery_id,omitempty"`
	ReviewedBy     string    `json:"reviewed_by,omitempty"`
	ReviewedAt     time.Time `json:"reviewed_at,omitempty"`
	Reason         string    `json:"reason,omitempty"`
	ReasonPresent  bool      `json:"reason_present"`
	EvidenceDigest string    `json:"evidence_digest,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// Validate rejects an incomplete rejection record or an oversized reason.
func (r Record) Validate() error {
	if err := required("id", r.ID); err != nil {
		return err
	}
	if err := required("workspace", r.Workspace); err != nil {
		return err
	}
	if err := required("source", r.Source); err != nil {
		return err
	}
	if !validSource(r.Source) {
		return fmt.Errorf("rejection: invalid source %q", r.Source)
	}
	if err := required("trigger", r.Trigger); err != nil {
		return err
	}
	if !validTrigger(r.Trigger) {
		return fmt.Errorf("rejection: invalid trigger %q", r.Trigger)
	}
	if !validStatus(r.Status) {
		return fmt.Errorf("rejection: invalid status %q", r.Status)
	}
	if err := required("run_id", r.RunID); err != nil {
		return err
	}
	if r.CreatedAt.IsZero() {
		return errors.New("rejection: created_at is required")
	}
	if utf8.RuneCountInString(r.Reason) > MaxReasonChars {
		return fmt.Errorf("rejection: reason is longer than %d characters", MaxReasonChars)
	}
	if strings.ContainsRune(r.Reason, 0) {
		return errors.New("rejection: reason contains a control character")
	}
	if credscan.Contains(r.Reason) {
		return errors.New("rejection: reason contains credential-shaped text")
	}
	for _, f := range []struct {
		name  string
		value string
		max   int
	}{
		{"id", r.ID, 128},
		{"workspace", r.Workspace, 128},
		{"run_id", r.RunID, 256},
		{"claim_id", r.ClaimID, 256},
		{"stage", r.Stage, 128},
		{"role", r.Role, 128},
		{"card", r.Card, MaxURLChars},
		{"pull_request", r.PullRequest, MaxURLChars},
		{"review_url", r.ReviewURL, MaxURLChars},
		{"comment_url", r.CommentURL, MaxURLChars},
		{"delivery_id", r.DeliveryID, 128},
		{"reviewed_by", r.ReviewedBy, 128},
		{"evidence_digest", r.EvidenceDigest, 256},
	} {
		if err := boundedLine(f.name, f.value, f.max); err != nil {
			return err
		}
	}
	if r.ReviewID < 0 || r.CommentID < 0 {
		return errors.New("rejection: review and comment ids must not be negative")
	}
	return nil
}

// Outcome is the record of one lesson turn. It records what was spent and
// what the turn produced, never the key value or the raw transcript.
type Outcome struct {
	RejectionID      string    `json:"rejection_id"`
	Status           string    `json:"status"`
	Reason           string    `json:"reason,omitempty"`
	Candidate        any       `json:"candidate,omitempty"`
	Findings         []string  `json:"findings,omitempty"`
	Model            string    `json:"model,omitempty"`
	KeyAlias         string    `json:"key_alias,omitempty"`
	KeyRevoked       bool      `json:"key_revoked,omitempty"`
	SpendUSD         float64   `json:"spend_usd,omitempty"`
	SpendKnown       bool      `json:"spend_known,omitempty"`
	PromptTokens     int       `json:"prompt_tokens,omitempty"`
	CompletionTokens int       `json:"completion_tokens,omitempty"`
	EvidenceDigest   string    `json:"evidence_digest,omitempty"`
	At               time.Time `json:"at"`
}

// Validate checks that an outcome names its rejection and uses a known status.
func (o Outcome) Validate() error {
	if err := required("rejection_id", o.RejectionID); err != nil {
		return err
	}
	if err := boundedLine("rejection_id", o.RejectionID, 128); err != nil {
		return err
	}
	switch o.Status {
	case OutcomeNoop, OutcomeCandidate, OutcomeRejected, OutcomeFailed:
	default:
		return fmt.Errorf("rejection: invalid outcome status %q", o.Status)
	}
	if o.At.IsZero() {
		return errors.New("rejection: outcome at is required")
	}
	if o.SpendUSD < 0 {
		return errors.New("rejection: spend_usd must not be negative")
	}
	if o.PromptTokens < 0 || o.CompletionTokens < 0 {
		return errors.New("rejection: token counts must not be negative")
	}
	if strings.ContainsRune(o.Reason, 0) {
		return errors.New("rejection: outcome reason contains a control character")
	}
	if utf8.RuneCountInString(o.Reason) > MaxReasonChars {
		return fmt.Errorf("rejection: outcome reason is longer than %d characters", MaxReasonChars)
	}
	if credscan.Contains(o.Reason) {
		return errors.New("rejection: outcome reason contains credential-shaped text")
	}
	if len(o.Findings) > 64 {
		return errors.New("rejection: too many findings")
	}
	for i, finding := range o.Findings {
		if strings.ContainsRune(finding, 0) {
			return fmt.Errorf("rejection: findings[%d] contains a control character", i)
		}
		if utf8.RuneCountInString(finding) > 500 {
			return fmt.Errorf("rejection: findings[%d] is longer than 500 characters", i)
		}
		if credscan.Contains(finding) {
			return fmt.Errorf("rejection: findings[%d] contains credential-shaped text", i)
		}
	}
	if err := validateCandidate(o.Candidate); err != nil {
		return err
	}
	for _, f := range []struct {
		name  string
		value string
		max   int
	}{
		{"model", o.Model, 256}, {"key_alias", o.KeyAlias, 256},
		{"evidence_digest", o.EvidenceDigest, 256},
	} {
		if err := boundedLine(f.name, f.value, f.max); err != nil {
			return err
		}
	}
	return nil
}

// PublishOutcome is the create-only record of one candidate publish attempt.
// It carries no token, raw request or response body; the message is bounded
// human-facing text.
type PublishOutcome struct {
	RejectionID string    `json:"rejection_id"`
	Status      string    `json:"status"`
	Mode        string    `json:"mode,omitempty"`
	LessonID    string    `json:"lesson_id,omitempty"`
	Path        string    `json:"path,omitempty"`
	PRURL       string    `json:"pr_url,omitempty"`
	PRNumber    int       `json:"pr_number,omitempty"`
	Branch      string    `json:"branch,omitempty"`
	Message     string    `json:"message,omitempty"`
	At          time.Time `json:"at"`
}

// Validate checks the record's identity, status and bounds.
func (p PublishOutcome) Validate() error {
	if err := required("rejection_id", p.RejectionID); err != nil {
		return err
	}
	if err := boundedLine("rejection_id", p.RejectionID, 128); err != nil {
		return err
	}
	switch p.Status {
	case PublishStatusPublished, PublishStatusAlreadyOpen,
		PublishStatusRejected, PublishStatusFailed:
	default:
		return fmt.Errorf("rejection: invalid publish outcome status %q", p.Status)
	}
	switch p.Mode {
	case "", PublishModeCreated, PublishModeReaffirmed, PublishModeSuperseded:
	default:
		return fmt.Errorf("rejection: invalid publish mode %q", p.Mode)
	}
	if p.Status == PublishStatusPublished && p.Mode == "" {
		return errors.New("rejection: published outcome requires a mode")
	}
	if p.At.IsZero() {
		return errors.New("rejection: publish outcome at is required")
	}
	if p.PRNumber < 0 {
		return errors.New("rejection: pr_number must not be negative")
	}
	for _, f := range []struct {
		name  string
		value string
		max   int
	}{
		{"mode", p.Mode, 32},
		{"lesson_id", p.LessonID, 64},
		{"path", p.Path, 512},
		{"pr_url", p.PRURL, MaxURLChars},
		{"branch", p.Branch, 512},
		{"message", p.Message, MaxReasonChars},
	} {
		if err := boundedLine(f.name, f.value, f.max); err != nil {
			return err
		}
	}
	return nil
}

// RetireRecord is the create-only record of one candidate retirement.
type RetireRecord struct {
	RejectionID string    `json:"rejection_id"`
	ReviewID    int64     `json:"review_id,omitempty"`
	Status      string    `json:"status"`
	PRURL       string    `json:"pr_url,omitempty"`
	Message     string    `json:"message,omitempty"`
	At          time.Time `json:"at"`
}

// RetireOutcome is an alias for RetireRecord for callers that speak of the
// retirement outcome rather than the record object.
type RetireOutcome = RetireRecord

// Validate checks the record's identity, status and bounds.
func (r RetireRecord) Validate() error {
	if err := required("rejection_id", r.RejectionID); err != nil {
		return err
	}
	if err := boundedLine("rejection_id", r.RejectionID, 128); err != nil {
		return err
	}
	if r.ReviewID < 0 {
		return errors.New("rejection: review_id must not be negative")
	}
	switch r.Status {
	case RetireStatusRetired, RetireStatusNoCandidate, RetireStatusFailed:
	default:
		return fmt.Errorf("rejection: invalid retire status %q", r.Status)
	}
	if r.At.IsZero() {
		return errors.New("rejection: retire record at is required")
	}
	for _, f := range []struct {
		name  string
		value string
		max   int
	}{
		{"pr_url", r.PRURL, MaxURLChars},
		{"message", r.Message, MaxReasonChars},
	} {
		if err := boundedLine(f.name, f.value, f.max); err != nil {
			return err
		}
	}
	return nil
}

func required(name, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("rejection: %s is required", name)
	}
	return nil
}

// SanitizeURL removes control characters, redacts credential-shaped text and
// clips an external URL to MaxURLChars. External readers and metadata must use
// it before a URL reaches a rejection record or the canonical evidence bundle.
func SanitizeURL(value string) string {
	value = strings.TrimSpace(value)
	value = strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(value)
	value = credscan.Redact(value)
	if value == "" {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= MaxURLChars {
		return value
	}
	if MaxURLChars <= 3 {
		return string(runes[:MaxURLChars])
	}
	return string(runes[:MaxURLChars-3]) + "..."
}

func boundedLine(name, value string, max int) error {
	if strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("rejection: %s contains a control character", name)
	}
	if utf8.RuneCountInString(value) > max {
		return fmt.Errorf("rejection: %s is longer than %d characters", name, max)
	}
	if credscan.Contains(value) {
		return fmt.Errorf("rejection: %s contains credential-shaped text", name)
	}
	return nil
}

// validateCandidate bounds and type-checks the JSON-shaped candidate carried by
// a turn outcome. It rejects non-JSON values, oversized payloads, excessive
// nesting/node counts and credential-shaped strings or keys.
func validateCandidate(candidate any) error {
	if candidate == nil {
		return nil
	}
	raw, err := json.Marshal(candidate)
	if err != nil {
		return fmt.Errorf("rejection: candidate is not JSON-encodable: %w", err)
	}
	if len(raw) > MaxCandidateJSONBytes {
		return fmt.Errorf("rejection: candidate is larger than %d bytes", MaxCandidateJSONBytes)
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return fmt.Errorf("rejection: candidate is not a JSON value: %w", err)
	}
	nodes := 0
	var walk func(value any, depth int) error
	walk = func(value any, depth int) error {
		if depth > 8 {
			return errors.New("rejection: candidate is nested too deeply")
		}
		nodes++
		if nodes > 512 {
			return errors.New("rejection: candidate has too many values")
		}
		switch v := value.(type) {
		case nil, bool, float64:
			return nil
		case string:
			if utf8.RuneCountInString(v) > 2000 {
				return errors.New("rejection: candidate string is too long")
			}
			if credscan.Contains(v) {
				return errors.New("rejection: candidate contains credential-shaped text")
			}
			return nil
		case []any:
			if len(v) > 128 {
				return errors.New("rejection: candidate list is too long")
			}
			for _, item := range v {
				if err := walk(item, depth+1); err != nil {
					return err
				}
			}
			return nil
		case map[string]any:
			if len(v) > 128 {
				return errors.New("rejection: candidate object has too many keys")
			}
			for key, item := range v {
				if utf8.RuneCountInString(key) > 128 || credscan.Contains(key) {
					return errors.New("rejection: candidate key is invalid")
				}
				if err := walk(item, depth+1); err != nil {
					return err
				}
			}
			return nil
		default:
			return fmt.Errorf("rejection: candidate has unsupported type %T", value)
		}
	}
	return walk(decoded, 0)
}

func validSource(source string) bool {
	switch source {
	case SourcePullRequestReview, SourcePullRequest, SourcePullRequestMerged,
		SourceBoardReview, SourceVerify, SourceRevert, SourceProduction:
		return true
	}
	return false
}

func validTrigger(trigger string) bool {
	switch trigger {
	case TriggerPRChangesRequested, TriggerPRClosedUnmerged, TriggerPRMerged,
		TriggerApprovalRejected, TriggerBoardRework, TriggerVerifyFailed,
		TriggerPRReverted, TriggerProductionFailed:
		return true
	}
	return false
}

func validDisposition(disposition string) bool {
	switch disposition {
	case DispositionReviewChangesRequested, DispositionPRClosedUnmerged,
		DispositionPRMerged, DispositionReviewDismissed, DispositionBoardReview,
		DispositionVerifyFailed, DispositionPRReverted, DispositionProductionFailed,
		DispositionStale:
		return true
	}
	return false
}

func validStatus(status string) bool {
	switch status {
	case StatusRecorded, StatusReasonless, StatusStale, StatusDismissed,
		StatusRoleUnresolved, StatusRetired, StatusReasonUnavailable,
		StatusPinnedConfigMissing, StatusEvidenceUnavailable:
		return true
	}
	return false
}

// K8s stores rejection signals, rejection records and turn outcomes as
// create-only ConfigMaps. The control plane already holds namespace-wide
// ConfigMap writes for factory snapshots, so this adds no RBAC.
type K8s struct {
	Client    kubernetes.Interface
	Namespace string
	// Now is the clock Prune uses when no explicit time is passed. Nil uses
	// time.Now.
	Now func() time.Time
}

// SignalRecorder writes a Signal. The interface keeps the handler seam small.
type SignalRecorder interface {
	RecordSignal(ctx context.Context, signal Signal) (bool, error)
	GetSignal(ctx context.Context, identifier string) (Signal, error)
}

var _ SignalRecorder = K8s{}

// RecordSignal creates the signal's ConfigMap. An existing object with the
// same event identity is a duplicate and not an error. An existing object
// whose stored data belongs to a different event is an error rather than a
// silently ignored write.
func (k K8s) RecordSignal(ctx context.Context, signal Signal) (bool, error) {
	if err := signal.Validate(); err != nil {
		return false, err
	}
	object, err := signalConfigMap(k, signal)
	if err != nil {
		return false, err
	}
	if k.Client == nil {
		return false, errors.New("rejection: recorder has no Kubernetes client")
	}
	if _, err := k.Client.CoreV1().ConfigMaps(k.Namespace).
		Create(ctx, object, metav1.CreateOptions{}); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return false, fmt.Errorf("rejection: create %s/%s: %w", k.Namespace, object.Name, err)
		}
		existing, getErr := k.readSignalConfigMap(ctx, object.Name)
		if getErr != nil {
			return false, fmt.Errorf("rejection: signal %q conflicts with an unreadable existing signal: %w", object.Name, getErr)
		}
		if !sameSignalIdentity(existing, signal) {
			return false, fmt.Errorf("rejection: signal %q already holds a different event id or identity", object.Name)
		}
		return false, nil
	}
	return true, nil
}

func (k K8s) readSignalConfigMap(ctx context.Context, name string) (Signal, error) {
	object, err := k.Client.CoreV1().ConfigMaps(k.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return Signal{}, err
	}
	raw := strings.TrimSpace(object.Data[DataRecord])
	if raw == "" {
		return Signal{}, fmt.Errorf("signal %q has no %s key", name, DataRecord)
	}
	var signal Signal
	if err := json.Unmarshal([]byte(raw), &signal); err != nil {
		return Signal{}, fmt.Errorf("decode signal %q: %w", name, err)
	}
	return signal, nil
}

// sameSignalIdentity compares the immutable event identity of two signals.
// Delivery id and receive time are per-delivery facts and may differ on a
// legitimate redelivery; everything that identifies the event, run and
// disposition must agree.
func sameSignalIdentity(a, b Signal) bool {
	return a.RejectionID == b.RejectionID &&
		a.Source == b.Source &&
		a.ProviderEventKey == b.ProviderEventKey &&
		a.Disposition == b.Disposition &&
		a.Workspace == b.Workspace &&
		a.RunID == b.RunID &&
		strings.EqualFold(strings.TrimSpace(a.Repository), strings.TrimSpace(b.Repository)) &&
		a.PullRequest == b.PullRequest &&
		a.ReviewID == b.ReviewID &&
		a.CommentID == b.CommentID &&
		strings.EqualFold(strings.TrimSpace(a.Reviewer), strings.TrimSpace(b.Reviewer))
}

func signalConfigMap(k K8s, signal Signal) (*corev1.ConfigMap, error) {
	raw, err := json.Marshal(signal)
	if err != nil {
		return nil, fmt.Errorf("rejection: encode signal: %w", err)
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      signal.ConfigMapName(),
			Namespace: k.Namespace,
			Labels:    map[string]string{LabelKind: LabelSignal},
			Annotations: map[string]string{
				AnnotationID:        signal.RejectionID,
				AnnotationKind:      LabelSignal,
				AnnotationCreatedAt: signal.ReceivedAt.UTC().Format(time.RFC3339Nano),
			},
		},
		Data: map[string]string{DataRecord: string(raw)},
	}, nil
}

// GetSignal reads a signal by its action-scoped signal key
// ("source:repository#event:action"), its shared event key, or its
// deterministic rejection id. When two action-scoped signals share a rejection
// id, the most recently received signal is returned; a caller that needs one
// action asks for the action-scoped signal key.
func (k K8s) GetSignal(ctx context.Context, identifier string) (Signal, error) {
	if k.Client == nil {
		return Signal{}, errors.New("rejection: recorder has no Kubernetes client")
	}
	id := strings.TrimSpace(identifier)
	if id == "" {
		return Signal{}, errors.New("rejection: signal identifier is required")
	}
	if strings.HasPrefix(id, SignalPrefix) {
		if signal, err := k.readSignalConfigMap(ctx, id); err == nil {
			return signal, nil
		} else if apierrors.IsNotFound(err) {
			return Signal{}, fmt.Errorf("%w: signal %q", ErrNotFound, id)
		} else {
			return Signal{}, fmt.Errorf("rejection: read signal %q: %w", id, err)
		}
	}
	// A composed signal key is the direct object name. An id starts with R-,
	// an actionless event key may have several action-scoped objects, and
	// need a label-scoped search because the name hashes the key.
	signal, directErr := k.readSignalConfigMap(ctx, SignalNameFromKey(id))
	if directErr == nil {
		return signal, nil
	}
	if !apierrors.IsNotFound(directErr) {
		return Signal{}, fmt.Errorf("rejection: read signal %q: %w", id, directErr)
	}
	// An action-scoped key names exactly one object. A miss is already the
	// final answer: listing every signal on each ordinary dismissal check or
	// lookup would turn a bounded direct read into an unbounded scan.
	if hasActionScope(id) {
		return Signal{}, fmt.Errorf("%w: signal %q", ErrNotFound, id)
	}
	list, listErr := k.Client.CoreV1().ConfigMaps(k.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: LabelKind + "=" + LabelSignal,
	})
	if listErr != nil {
		return Signal{}, fmt.Errorf("rejection: list signals: %w", listErr)
	}
	var best Signal
	found := false
	for i := range list.Items {
		item := &list.Items[i]
		var candidate Signal
		raw := strings.TrimSpace(item.Data[DataRecord])
		if raw == "" || json.Unmarshal([]byte(raw), &candidate) != nil {
			continue
		}
		matches := item.Annotations[AnnotationID] == id || candidate.RejectionID == id ||
			candidate.EventKey() == id || candidate.SignalKey() == id || item.Name == id
		if !matches {
			continue
		}
		if !found || candidate.ReceivedAt.After(best.ReceivedAt) ||
			(candidate.ReceivedAt.Equal(best.ReceivedAt) && candidate.SignalKey() > best.SignalKey()) {
			best = candidate
			found = true
		}
	}
	if !found {
		return Signal{}, fmt.Errorf("%w: signal %q", ErrNotFound, id)
	}
	return best, nil
}

// hasActionScope reports whether identifier ends with one of the known signal
// actions. Such a key hashes directly to one object and must not fall back to
// a label-selected list.
func hasActionScope(identifier string) bool {
	for _, action := range []string{
		SignalActionSubmitted, SignalActionDismissed,
		SignalActionClosed, SignalActionMerged, SignalActionReverted,
		SignalActionReported, SignalActionStale,
	} {
		if strings.HasSuffix(identifier, ":"+action) {
			return true
		}
	}
	return false
}

// GetSignalForAction reads one action-scoped signal explicitly. Callers that
// need a specific fact - a dismissal or retirement, for example - use this
// instead of GetSignal(rejectionID), because a submitted and a dismissed review
// share the rejection id and the most recent one may be the other action.
func (k K8s) GetSignalForAction(ctx context.Context, eventKey, action string) (Signal, error) {
	if strings.TrimSpace(eventKey) == "" {
		return Signal{}, errors.New("rejection: signal event key is required")
	}
	action = strings.TrimSpace(action)
	if action == "" {
		return Signal{}, errors.New("rejection: signal action is required")
	}
	key := SignalKey(eventKey, action)
	if k.Client == nil {
		return Signal{}, errors.New("rejection: recorder has no Kubernetes client")
	}
	signal, err := k.readSignalConfigMap(ctx, SignalNameFromKey(key))
	if err != nil {
		if apierrors.IsNotFound(err) {
			return Signal{}, fmt.Errorf("%w: signal %q", ErrNotFound, key)
		}
		return Signal{}, fmt.Errorf("rejection: read signal %q: %w", key, err)
	}
	if signal.SignalKey() != key {
		return Signal{}, fmt.Errorf("rejection: signal %q holds key %q", key, signal.SignalKey())
	}
	return signal, nil
}

// RecordRejection creates the immutable rejection record. AlreadyExists is a
// duplicate, matching every other create-only record in the loop.
func (k K8s) RecordRejection(ctx context.Context, record Record) (bool, error) {
	if err := record.Validate(); err != nil {
		return false, err
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return false, fmt.Errorf("rejection: encode record: %w", err)
	}
	object := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      RecordName(record.ID),
			Namespace: k.Namespace,
			Labels:    map[string]string{LabelKind: LabelRecord},
			Annotations: map[string]string{
				AnnotationID:        record.ID,
				AnnotationKind:      LabelRecord,
				AnnotationCreatedAt: record.CreatedAt.UTC().Format(time.RFC3339Nano),
			},
		},
		Data: map[string]string{DataRecord: string(raw)},
	}
	return k.create(ctx, object)
}

// GetRejection reads a rejection record by its id.
func (k K8s) GetRejection(ctx context.Context, rejectionID string) (Record, error) {
	if k.Client == nil {
		return Record{}, errors.New("rejection: recorder has no Kubernetes client")
	}
	id := strings.TrimSpace(rejectionID)
	if id == "" {
		return Record{}, errors.New("rejection: rejection id is required")
	}
	object, err := k.Client.CoreV1().ConfigMaps(k.Namespace).
		Get(ctx, RecordName(id), metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return Record{}, fmt.Errorf("%w: rejection %q", ErrNotFound, id)
		}
		return Record{}, fmt.Errorf("rejection: read record %q: %w", id, err)
	}
	var record Record
	raw := strings.TrimSpace(object.Data[DataRecord])
	if raw == "" {
		return Record{}, fmt.Errorf("rejection: record %q has no %s key", id, DataRecord)
	}
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return Record{}, fmt.Errorf("rejection: decode record %q: %w", id, err)
	}
	if record.ID != id {
		return Record{}, fmt.Errorf("rejection: record %q holds id %q", id, record.ID)
	}
	return record, nil
}

// RecordOutcome creates the create-only lesson turn outcome.
func (k K8s) RecordOutcome(ctx context.Context, outcome Outcome) (bool, error) {
	if err := outcome.Validate(); err != nil {
		return false, err
	}
	raw, err := json.Marshal(outcome)
	if err != nil {
		return false, fmt.Errorf("rejection: encode outcome: %w", err)
	}
	object := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      OutcomeName(outcome.RejectionID),
			Namespace: k.Namespace,
			Labels:    map[string]string{LabelKind: LabelOutcome},
			Annotations: map[string]string{
				AnnotationID:        outcome.RejectionID,
				AnnotationKind:      LabelOutcome,
				AnnotationCreatedAt: outcome.At.UTC().Format(time.RFC3339Nano),
			},
		},
		Data: map[string]string{DataRecord: string(raw)},
	}
	return k.create(ctx, object)
}

// GetOutcome reads the turn outcome for a rejection id.
func (k K8s) GetOutcome(ctx context.Context, rejectionID string) (Outcome, error) {
	if k.Client == nil {
		return Outcome{}, errors.New("rejection: recorder has no Kubernetes client")
	}
	id := strings.TrimSpace(rejectionID)
	if id == "" {
		return Outcome{}, errors.New("rejection: rejection id is required")
	}
	object, err := k.Client.CoreV1().ConfigMaps(k.Namespace).
		Get(ctx, OutcomeName(id), metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return Outcome{}, fmt.Errorf("%w: outcome for rejection %q", ErrNotFound, id)
		}
		return Outcome{}, fmt.Errorf("rejection: read outcome %q: %w", id, err)
	}
	var outcome Outcome
	raw := strings.TrimSpace(object.Data[DataRecord])
	if raw == "" {
		return Outcome{}, fmt.Errorf("rejection: outcome %q has no %s key", id, DataRecord)
	}
	if err := json.Unmarshal([]byte(raw), &outcome); err != nil {
		return Outcome{}, fmt.Errorf("rejection: decode outcome %q: %w", id, err)
	}
	if outcome.RejectionID != id {
		return Outcome{}, fmt.Errorf("rejection: outcome %q holds rejection %q", id, outcome.RejectionID)
	}
	return outcome, nil
}

// RecordPublishOutcome creates the create-only publish outcome.
func (k K8s) RecordPublishOutcome(ctx context.Context, outcome PublishOutcome) (bool, error) {
	if err := outcome.Validate(); err != nil {
		return false, err
	}
	raw, err := json.Marshal(outcome)
	if err != nil {
		return false, fmt.Errorf("rejection: encode publish outcome: %w", err)
	}
	object := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      PublishName(outcome.RejectionID),
			Namespace: k.Namespace,
			Labels:    map[string]string{LabelKind: LabelPublish},
			Annotations: map[string]string{
				AnnotationID:        outcome.RejectionID,
				AnnotationKind:      LabelPublish,
				AnnotationCreatedAt: outcome.At.UTC().Format(time.RFC3339Nano),
			},
		},
		Data: map[string]string{DataRecord: string(raw)},
	}
	return k.create(ctx, object)
}

// GetPublishOutcome reads the publish outcome for a rejection id.
func (k K8s) GetPublishOutcome(ctx context.Context, rejectionID string) (PublishOutcome, error) {
	if k.Client == nil {
		return PublishOutcome{}, errors.New("rejection: recorder has no Kubernetes client")
	}
	id := strings.TrimSpace(rejectionID)
	if id == "" {
		return PublishOutcome{}, errors.New("rejection: rejection id is required")
	}
	object, err := k.Client.CoreV1().ConfigMaps(k.Namespace).
		Get(ctx, PublishName(id), metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return PublishOutcome{}, fmt.Errorf("%w: publish outcome for rejection %q", ErrNotFound, id)
		}
		return PublishOutcome{}, fmt.Errorf("rejection: read publish outcome %q: %w", id, err)
	}
	var outcome PublishOutcome
	raw := strings.TrimSpace(object.Data[DataRecord])
	if raw == "" {
		return PublishOutcome{}, fmt.Errorf("rejection: publish outcome %q has no %s key", id, DataRecord)
	}
	if err := json.Unmarshal([]byte(raw), &outcome); err != nil {
		return PublishOutcome{}, fmt.Errorf("rejection: decode publish outcome %q: %w", id, err)
	}
	if outcome.RejectionID != id {
		return PublishOutcome{}, fmt.Errorf("rejection: publish outcome %q holds rejection %q", id, outcome.RejectionID)
	}
	return outcome, nil
}

// RecordRetire creates the create-only retirement record.
func (k K8s) RecordRetire(ctx context.Context, record RetireRecord) (bool, error) {
	if err := record.Validate(); err != nil {
		return false, err
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return false, fmt.Errorf("rejection: encode retire record: %w", err)
	}
	object := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      RetireName(record.RejectionID),
			Namespace: k.Namespace,
			Labels:    map[string]string{LabelKind: LabelRetire},
			Annotations: map[string]string{
				AnnotationID:        record.RejectionID,
				AnnotationKind:      LabelRetire,
				AnnotationCreatedAt: record.At.UTC().Format(time.RFC3339Nano),
			},
		},
		Data: map[string]string{DataRecord: string(raw)},
	}
	return k.create(ctx, object)
}

// RecordRetireOutcome is an alias for RecordRetire.
func (k K8s) RecordRetireOutcome(ctx context.Context, record RetireRecord) (bool, error) {
	return k.RecordRetire(ctx, record)
}

// GetRetire reads the retirement record for a rejection id.
func (k K8s) GetRetire(ctx context.Context, rejectionID string) (RetireRecord, error) {
	if k.Client == nil {
		return RetireRecord{}, errors.New("rejection: recorder has no Kubernetes client")
	}
	id := strings.TrimSpace(rejectionID)
	if id == "" {
		return RetireRecord{}, errors.New("rejection: rejection id is required")
	}
	object, err := k.Client.CoreV1().ConfigMaps(k.Namespace).
		Get(ctx, RetireName(id), metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return RetireRecord{}, fmt.Errorf("%w: retire record for rejection %q", ErrNotFound, id)
		}
		return RetireRecord{}, fmt.Errorf("rejection: read retire record %q: %w", id, err)
	}
	var record RetireRecord
	raw := strings.TrimSpace(object.Data[DataRecord])
	if raw == "" {
		return RetireRecord{}, fmt.Errorf("rejection: retire record %q has no %s key", id, DataRecord)
	}
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return RetireRecord{}, fmt.Errorf("rejection: decode retire record %q: %w", id, err)
	}
	if record.RejectionID != id {
		return RetireRecord{}, fmt.Errorf("rejection: retire record %q holds rejection %q", id, record.RejectionID)
	}
	return record, nil
}

func (k K8s) create(ctx context.Context, object *corev1.ConfigMap) (bool, error) {
	if k.Client == nil {
		return false, errors.New("rejection: recorder has no Kubernetes client")
	}
	if _, err := k.Client.CoreV1().ConfigMaps(k.Namespace).
		Create(ctx, object, metav1.CreateOptions{}); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("rejection: create %s/%s: %w", k.Namespace, object.Name, err)
	}
	return true, nil
}

// Prune deletes all rejection records (signals, records and outcomes) older
// than Retention. Passing now makes the clock explicit; with none the injected
// clock or time.Now is used. Malformed timestamps are skipped rather than
// deleting an object whose age cannot be established.
func (k K8s) Prune(ctx context.Context, now ...time.Time) (int, error) {
	if k.Client == nil {
		return 0, errors.New("rejection: recorder has no Kubernetes client")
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
		LabelSelector: LabelKind,
	})
	if err != nil {
		return 0, fmt.Errorf("rejection: list records: %w", err)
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
			return deleted, fmt.Errorf("rejection: prune %s: %w", object.Name, err)
		}
		deleted++
	}
	return deleted, nil
}

func createdFromObject(object *corev1.ConfigMap) (time.Time, bool) {
	if stamp := strings.TrimSpace(object.Annotations[AnnotationCreatedAt]); stamp != "" {
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if parsed, err := time.Parse(layout, stamp); err == nil {
				return parsed.UTC(), true
			}
		}
	}
	if raw := strings.TrimSpace(object.Data[DataRecord]); raw != "" {
		var envelope struct {
			ReceivedAt time.Time `json:"received_at"`
			CreatedAt  time.Time `json:"created_at"`
			At         time.Time `json:"at"`
		}
		if err := json.Unmarshal([]byte(raw), &envelope); err == nil {
			for _, stamp := range []time.Time{envelope.CreatedAt, envelope.ReceivedAt, envelope.At} {
				if !stamp.IsZero() {
					return stamp.UTC(), true
				}
			}
		}
	}
	if !object.CreationTimestamp.IsZero() {
		return object.CreationTimestamp.UTC(), true
	}
	return time.Time{}, false
}
