// Package runtimebuild implements the platform-hosted runtime builder: the
// build API and records, the GitHub Actions build adapter, the pin proposer and
// the base-update coordinator.
//
// A build produces a digest-pinned image and a reviewed pin pull request in
// the configuration repository. It never merges and never writes the default
// branch; a runtime becomes selectable only after a human merges the pin and
// factory sync publishes a snapshot (internal/factory).
package runtimebuild

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Build statuses. Terminal states never regress; the only forward transition
// out of a terminal state is a pin retry for a build whose image succeeded but
// whose pin proposal failed.
const (
	StatusQueued      = "queued"
	StatusDispatching = "dispatching"
	StatusBuilding    = "building"
	StatusPinning     = "pinning"
	StatusSucceeded   = "succeeded"
	StatusFailed      = "failed"
	StatusCanceled    = "canceled"
)

// Build triggers. base_update is server-controlled; a user request can never
// set it.
const (
	TriggerRequest    = "request"
	TriggerBaseUpdate = "base_update"
)

// Pin states recorded on a build.
const (
	PinNone       = "none"
	PinPending    = "pending"
	PinOpen       = "open"
	PinMerged     = "merged"
	PinSuperseded = "superseded"
	PinFailed     = "failed"
	PinClosed     = "closed"
)

// Signature statuses. Signing is best effort and never fails a build.
const (
	SignatureSigned   = "signed"
	SignatureUnsigned = "unsigned"
	SignatureFailed   = "failed"
)

// Lifecycle and failure stages. Failure stages are the bounded taxonomy in
// ledger/specs/runtime-builder.md §8.
const (
	StageQueued      = "queued"
	StageValidation  = "validation"
	StageRecipeFetch = "recipe_fetch"
	StageDispatch    = "dispatch"
	StageRunner      = "runner"
	StageBase        = "base"
	StageSetup       = "setup"
	StageBuild       = "build"
	StagePush        = "push"
	StageManifest    = "manifest"
	StagePoll        = "poll"
	StagePin         = "pin"
	StageSign        = "sign"
	StageComplete    = "complete"
)

// failureReasons is the closed stage/reason taxonomy. A workflow result naming
// an unknown pair is rejected as runner/result_invalid rather than stored.
var failureReasons = map[string]map[string]bool{
	StageValidation: {
		"bad_request":          true,
		"recipe_invalid":       true,
		"recipe_name_mismatch": true,
		"recipe_too_large":     true,
		"secret_like_literal":  true,
		"platforms_invalid":    true,
		"base_not_harness":     true,
		"base_digest_mismatch": true,
		"registry_not_allowed": true,
	},
	StageRecipeFetch: {
		"commit_not_found":   true,
		"recipe_not_found":   true,
		"fetch_unauthorized": true,
		"fetch_failed":       true,
	},
	StageDispatch: {
		"workflow_dispatch_failed": true,
		"workflow_not_found":       true,
		"app_not_configured":       true,
		"dispatch_unauthorized":    true,
	},
	StageRunner: {
		"workflow_failed":  true,
		"runner_lost":      true,
		"canceled":         true,
		"timeout":          true,
		"artifact_missing": true,
		"result_invalid":   true,
	},
	StageBase: {
		"base_pull_failed":                true,
		"base_digest_verification_failed": true,
	},
	StageSetup: {
		"setup_failed": true,
	},
	StageBuild: {
		"build_failed":          true,
		"memory_limit":          true,
		"disk_exhausted":        true,
		"platform_build_failed": true,
	},
	StagePush: {
		"push_failed":          true,
		"registry_auth_failed": true,
		"tag_conflict":         true,
	},
	StageManifest: {
		"platform_missing": true,
		"digest_missing":   true,
	},
	StagePoll: {
		"github_api_failed":        true,
		"artifact_download_failed": true,
	},
	StagePin: {
		"pin_pr_failed":     true,
		"pin_conflict":      true,
		"pin_token_missing": true,
		"pin_unauthorized":  true,
	},
	StageSign: {
		"signature_failed": true,
	},
}

// ValidFailure reports whether stage/reason is part of the bounded taxonomy.
func ValidFailure(stage, reason string) bool {
	reasons, ok := failureReasons[stage]
	return ok && reasons[reason]
}

// Terminal reports whether a build status is terminal.
func Terminal(status string) bool {
	switch status {
	case StatusSucceeded, StatusFailed, StatusCanceled:
		return true
	}
	return false
}

// ActiveStatus reports whether a build status counts against builder
// concurrency and holds the per-runtime active slot.
func ActiveStatus(status string) bool {
	switch status {
	case StatusQueued, StatusDispatching, StatusBuilding, StatusPinning:
		return true
	}
	return false
}

// Failure is the bounded failure record on a build: a stage, a reason code, an
// optional setup step index and platform, and a scrubbed message of at most
// MaxFailureMessage characters.
type Failure struct {
	Stage    string `json:"stage"`
	Reason   string `json:"reason"`
	Step     *int   `json:"step,omitempty"`
	Platform string `json:"platform,omitempty"`
	Message  string `json:"message,omitempty"`
}

// MaxFailureMessage bounds failure messages and log excerpts.
const MaxFailureMessage = 512

// MaxLogText bounds the stored build log (256 KiB, default). Full logs remain
// in GitHub Actions retention.
const MaxLogText = 256 * 1024

// MaxLogExcerpt bounds the API's logs_excerpt field.
const MaxLogExcerpt = 4096

// RecipeRef identifies the recipe bytes a build consumed.
type RecipeRef struct {
	Repository string `json:"repository"`
	Commit     string `json:"commit"`
	Path       string `json:"path"`
	Name       string `json:"name"`
	Digest     string `json:"digest"`
}

// BaseRef is the digest-pinned platform harness base a build used.
type BaseRef struct {
	Image  string `json:"image"`
	Digest string `json:"digest"`
}

// Reference returns image@digest.
func (b BaseRef) Reference() string { return b.Image + "@" + b.Digest }

// PlatformsRef records requested and actually published platforms.
type PlatformsRef struct {
	Requested []string `json:"requested"`
	Actual    []string `json:"actual,omitempty"`
}

// ImageRef records the published image and per-platform digests.
type ImageRef struct {
	Reference       string            `json:"reference,omitempty"`
	Digest          string            `json:"digest,omitempty"`
	PlatformDigests map[string]string `json:"platform_digests,omitempty"`
}

// PinRef records the pin PR attempt for a build.
type PinRef struct {
	State      string `json:"state"`
	Repository string `json:"repository,omitempty"`
	Branch     string `json:"branch,omitempty"`
	PRURL      string `json:"pr_url,omitempty"`
	PRNumber   int    `json:"pr_number,omitempty"`
	Superseded bool   `json:"superseded"`
}

// RequestedBy is the verified principal that requested a build: subject and
// login only, never a token.
type RequestedBy struct {
	Subject string `json:"subject,omitempty"`
	Login   string `json:"login,omitempty"`
}

// StageEvent is one recorded stage transition.
type StageEvent struct {
	Stage  string    `json:"stage"`
	At     time.Time `json:"at"`
	Detail string    `json:"detail,omitempty"`
}

// Build is one durable runtime build record and its API read model. Internal
// fields are persisted but never serialized to API responses; the HTTP handler
// serves Build directly.
type Build struct {
	ID                 string       `json:"id"`
	Status             string       `json:"status"`
	Stage              string       `json:"stage"`
	Recipe             RecipeRef    `json:"recipe"`
	Base               BaseRef      `json:"base"`
	Platforms          PlatformsRef `json:"platforms"`
	Image              ImageRef     `json:"image"`
	ProvenanceRef      string       `json:"provenance_ref,omitempty"`
	SBOMRef            string       `json:"sbom_ref,omitempty"`
	Signature          string       `json:"signature,omitempty"`
	SignatureRef       string       `json:"signature_ref,omitempty"`
	Failure            *Failure     `json:"failure,omitempty"`
	LogsRef            string       `json:"logs_ref,omitempty"`
	LogsExcerpt        string       `json:"logs_excerpt,omitempty"`
	Pin                PinRef       `json:"pin"`
	Trigger            string       `json:"trigger"`
	PreviousBaseDigest string       `json:"previous_base_digest,omitempty"`
	RequestedBy        RequestedBy  `json:"requested_by"`
	StageHistory       []StageEvent `json:"stage_history"`
	CreatedAt          time.Time    `json:"created_at"`
	UpdatedAt          time.Time    `json:"updated_at"`
	TerminalAt         *time.Time   `json:"terminal_at,omitempty"`

	// Internal persisted fields. None of these appear in the API response.
	IdempotencyKey    string     `json:"-"`
	RequestHash       string     `json:"-"`
	ContentKey        string     `json:"-"`
	CancelPending     bool       `json:"-"`
	RecipeYAML        string     `json:"-"`
	ImageRepository   string     `json:"-"`
	WorkflowRunID     int64      `json:"-"`
	WorkflowRunURL    string     `json:"-"`
	WorkflowJobID     int64      `json:"-"`
	ArtifactID        int64      `json:"-"`
	DispatchStartedAt *time.Time `json:"-"`
	BuiltAt           *time.Time `json:"-"`
	PollAfter         *time.Time `json:"-"`
	PollFailures      int        `json:"-"`
	LeaseOwner        string     `json:"-"`
	LeaseUntil        *time.Time `json:"-"`
	PinError          string     `json:"-"`
	LogText           string     `json:"-"`
}

// SyncDerived refreshes the API-visible derived fields from the record.
func (b *Build) SyncDerived() {
	if b.Platforms.Requested == nil {
		b.Platforms.Requested = []string{}
	}
	var actual []string
	for _, platform := range b.Platforms.Requested {
		if _, ok := b.Image.PlatformDigests[platform]; ok {
			actual = append(actual, platform)
		}
	}
	// Include any platform digest not present in requested (defensive: should
	// never happen, but never hide a published platform).
	for platform := range b.Image.PlatformDigests {
		found := false
		for _, existing := range actual {
			if existing == platform {
				found = true
				break
			}
		}
		if !found {
			actual = append(actual, platform)
		}
	}
	b.Platforms.Actual = actual
	if b.Image.Digest != "" && b.ImageRepository != "" {
		b.Image.Reference = b.ImageRepository + "@" + b.Image.Digest
	}
	b.Pin.Superseded = b.Pin.State == PinSuperseded
	if b.Recipe.Name != "" && b.Recipe.Path == "" {
		b.Recipe.Path = "runtimes/" + b.Recipe.Name + ".yaml"
	}
	if b.Trigger == "" {
		b.Trigger = TriggerRequest
	}
	if b.Pin.State == "" {
		b.Pin.State = PinNone
	}
	if b.LogText != "" {
		b.LogsExcerpt = Truncate(b.LogText, MaxLogExcerpt)
		b.LogsRef = b.WorkflowRunURL
	}
}

// AddStage appends a stage history event, bounded to 64 entries.
func (b *Build) AddStage(stage, detail string, now time.Time) {
	b.Stage = stage
	b.StageHistory = append(b.StageHistory, StageEvent{Stage: stage, At: now.UTC(), Detail: truncateString(detail, 200)})
	if len(b.StageHistory) > 64 {
		b.StageHistory = b.StageHistory[len(b.StageHistory)-64:]
	}
}

// SetFailure records a terminal failure with bounded, scrubbed fields.
func (b *Build) SetFailure(stage, reason string, step *int, platform, message string, now time.Time) {
	if !ValidFailure(stage, reason) {
		stage, reason = StageRunner, "result_invalid"
	}
	message = Scrub(Truncate(strings.TrimSpace(message), MaxFailureMessage))
	b.Failure = &Failure{Stage: stage, Reason: reason, Step: step, Platform: platform, Message: message}
	b.Status = StatusFailed
	b.Stage = stage
	b.TerminalAt = timePtr(now.UTC())
	b.AddStage(stage, reason, now)
	b.LeaseOwner = ""
	b.LeaseUntil = nil
	b.SyncDerived()
}

// ClearFailure clears a failure record before a pin retry.
func (b *Build) ClearFailure() { b.Failure = nil }

func timePtr(t time.Time) *time.Time { return &t }

// FailureError is a synchronous API failure carrying the HTTP status and a
// bounded reason code from the validation or recipe_fetch taxonomy.
type FailureError struct {
	Status  int
	Stage   string
	Reason  string
	Message string
}

func (e *FailureError) Error() string {
	if e.Reason == "" {
		return e.Message
	}
	return e.Reason + ": " + e.Message
}

// NewValidationError builds a 422 validation failure.
func NewValidationError(reason, format string, args ...any) *FailureError {
	return &FailureError{
		Status: 422, Stage: StageValidation, Reason: reason,
		Message: Scrub(Truncate(fmt.Sprintf(format, args...), MaxFailureMessage)),
	}
}

// NewFetchError builds a 422 recipe-fetch failure.
func NewFetchError(reason, format string, args ...any) *FailureError {
	return &FailureError{
		Status: 422, Stage: StageRecipeFetch, Reason: reason,
		Message: Scrub(Truncate(fmt.Sprintf(format, args...), MaxFailureMessage)),
	}
}

// ListFilter selects builds for GET /v1/runtime-builds.
type ListFilter struct {
	Runtime string
	Status  string
	Limit   int
	Cursor  string
}

// BuildList is the list response envelope.
type BuildList struct {
	Items      []Build `json:"items"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

// CreateRequest is the public POST /v1/runtime-builds body.
type CreateRequest struct {
	Repository string   `json:"repository"`
	Commit     string   `json:"commit"`
	Runtime    string   `json:"runtime"`
	RecipePath string   `json:"recipe_path"`
	Platforms  []string `json:"platforms"`
}

// BaseState is the single runtime_base_state row.
type BaseState struct {
	CurrentBaseDigest string     `json:"current_base_digest"`
	LastSeenDigest    string     `json:"last_seen_digest"`
	AppliedAt         *time.Time `json:"applied_at,omitempty"`
}

// BaseUpdateRequest is the internal base-update trigger body.
type BaseUpdateRequest struct {
	BaseDigest string `json:"base_digest"`
	DryRun     bool   `json:"dry_run"`
	Force      bool   `json:"force"`
}

// BaseUpdateAction reports one affected recipe in a sweep.
type BaseUpdateAction struct {
	Runtime            string `json:"runtime"`
	PreviousBaseDigest string `json:"previous_base_digest,omitempty"`
	BuildID            string `json:"build_id,omitempty"`
	Status             string `json:"status,omitempty"`
	Action             string `json:"action"`
}

// BaseUpdateSkipped reports one recipe the sweep did not rebuild.
type BaseUpdateSkipped struct {
	Runtime string `json:"runtime"`
	Reason  string `json:"reason"`
}

// BaseUpdateReport is the result of one base-change sweep.
type BaseUpdateReport struct {
	BaseDigest string              `json:"base_digest"`
	Previous   string              `json:"previous_digest,omitempty"`
	DryRun     bool                `json:"dry_run"`
	Changed    bool                `json:"changed"`
	AppliedAt  *time.Time          `json:"applied_at,omitempty"`
	Affected   []BaseUpdateAction  `json:"affected"`
	Skipped    []BaseUpdateSkipped `json:"skipped"`
}

// ErrNotFound reports a missing build record.
var ErrNotFound = errors.New("runtimebuild: not found")

// ErrIdempotencyConflict reports reuse of an Idempotency-Key with a different
// body.
var ErrIdempotencyConflict = errors.New("runtimebuild: idempotency key reused with a different body")

// ErrActiveConflict reports another active build for the same runtime.
var ErrActiveConflict = errors.New("runtimebuild: another build is active for this runtime")

// ErrNotCancelable reports a cancel request for a build that cannot be
// canceled (terminal or pinning).
var ErrNotCancelable = errors.New("runtimebuild: build cannot be canceled")

// ErrLeaseLost reports that a worker no longer owns a build lease or the build
// reached a terminal state concurrently.
var ErrLeaseLost = errors.New("runtimebuild: build lease lost")

// ErrPinNotRetryable reports a pin re-emit for a build that does not have a
// verified image with a failed pin stage.
var ErrPinNotRetryable = errors.New("runtimebuild: build pin is not retryable")

// ErrInvalidCursor reports a malformed list pagination cursor.
var ErrInvalidCursor = errors.New("runtimebuild: invalid pagination cursor")

// ErrRecipeTooLarge reports a recipe that exceeds the 32 KiB bound before its
// content can be fetched.
var ErrRecipeTooLarge = errors.New("runtimebuild: recipe exceeds the size bound")

// NewBuildID returns a fresh rb_<uuid v4> build id.
func NewBuildID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// crypto/rand failing is not recoverable; panic is consistent with
		// other identity-generation paths in this repository.
		panic(fmt.Sprintf("runtimebuild: generate build id: %v", err))
	}
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	return "rb_" + hex.EncodeToString(buf[4:6]) + "-" +
		hex.EncodeToString(buf[6:8]) + "-" +
		hex.EncodeToString(buf[8:10]) + "-" +
		hex.EncodeToString(buf[10:12]) + "-" +
		hex.EncodeToString(buf[12:16])
}

// HashRequest returns the hex SHA-256 of a request body for idempotency.
func HashRequest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Truncate bounds s to max bytes without splitting a UTF-8 rune when possible.
func Truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := s[:max]
	for len(cut) > 0 {
		r := []rune(cut)
		if len(string(r)) <= max {
			return string(r)
		}
		cut = cut[:len(cut)-1]
	}
	return ""
}

// truncateString bounds a short detail string.
func truncateString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// NewRequestHash builds a deterministic request hash from canonical fields.
func NewRequestHash(parts ...string) string {
	return HashRequest([]byte(strings.Join(parts, "\x00")))
}

// DisplayID trims a sha256: prefix for branch names and titles.
func shortDigest(digest string) string {
	digest = strings.TrimPrefix(strings.TrimSpace(digest), "sha256:")
	if len(digest) > 12 {
		digest = digest[:12]
	}
	return digest
}

// RequestedPrincipal returns the RequestedBy for a principal-like input.
func RequestedPrincipal(subject, login string) RequestedBy {
	return RequestedBy{Subject: strings.TrimSpace(subject), Login: strings.TrimSpace(login)}
}

// context carries nothing extra today; the alias keeps the package's public
// methods explicit about cancellation.
var _ = context.Canceled
