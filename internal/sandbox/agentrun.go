package sandbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/mcpconfig"
)

// ErrNotImplemented is returned by Stub. It is never wrapped, so callers can
// test for it with errors.Is.
var ErrNotImplemented = errors.New("sandbox: runtime adapter not implemented")

// ErrRunNotFound reports a Sandbox the runtime no longer holds. It is wrapped,
// so callers test for it with errors.Is.
var ErrRunNotFound = errors.New("sandbox: run not found")

// GitTokenRefresher is an optional runtime capability that rotates the
// repository credential in a live run's Secret before its client-side TTL
// expires. The token is written only to the run Secret; it never enters
// workflow history or the run record.
type GitTokenRefresher interface {
	RefreshGitToken(ctx context.Context, ref RunRef, token string) error
}

// AgentRun is the runtime-neutral seam between the control plane and whichever
// sandbox runtime is selected by runtime.mode. The control plane never talks
// to agent-sandbox or kagent CRDs directly; the adapter for the selected
// runtime translates these calls.
type AgentRun interface {
	// Create asks the runtime to create the pod described by req.
	Create(ctx context.Context, req RunRequest) (RunRef, error)
	// Status reports the runtime phase of ref.
	Status(ctx context.Context, ref RunRef) (RunState, error)
	// Cancel asks the runtime to stop ref without removing it.
	Cancel(ctx context.Context, ref RunRef) error
	// Delete removes ref and any runtime-managed resources behind it.
	Delete(ctx context.Context, ref RunRef) error
}

// Attributes are the run identifiers carried into pod labels and telemetry.
type Attributes struct {
	WorkspaceID string
	ProjectID   string
	SpecID      string
	Agent       string
}

// EnvVar is one environment entry a runtime bundle contributes. Value and
// SecretName/SecretKey are mutually exclusive.
type EnvVar struct {
	Name       string
	Value      string
	SecretName string
	SecretKey  string
}

// ImagePullErrorType labels the non-retryable activity error a bad image
// produces. The workflow maps it to the run's failure message without waiting
// for the readiness budget.
const ImagePullErrorType = "ImagePull"

// ImagePullError reports an image the pod cannot pull. Image is the reference
// and Reason the container runtime's waiting reason.
type ImagePullError struct {
	Image  string
	Reason string
}

// Error implements error with the message the run records.
func (e *ImagePullError) Error() string {
	return fmt.Sprintf("run pod cannot pull image %s: %s", e.Image, e.Reason)
}

// RunRequest is everything a runtime adapter needs to create an agent pod.
type RunRequest struct {
	RunID     string
	Namespace string
	// Image overrides the template's agent container image when set.
	Image string
	// TeamImage is true when runtime.yaml pinned Image. The adapter then
	// omits the template's command and args so the image's entrypoint runs.
	TeamImage bool
	// Kind is "shell" or "coding". A coding run uses the image's ENTRYPOINT,
	// mounts a workspace volume, and applies Resources.
	Kind string
	// Resources overrides the template container's resource profile. Nil
	// keeps the template's.
	Resources *Resources
	// GitToken is the repository credential for a coding run. The adapter
	// writes it to the run Secret under its own key; it never becomes a
	// literal environment value.
	GitToken string
	// Task is the untrusted card body. CardTitle and CardURL are the rest of
	// the card input; all three are pinned into the pod environment.
	Task      string
	CardTitle string
	CardURL   string
	// Repository is the owner/name the wrapper clones. It is platform
	// configuration, not a team value.
	Repository string
	// Branch, when set on a follow-up coding run, is the linked agentarch/run-*
	// branch the wrapper checks out, commits on top of and fast-forwards.
	Branch string
	// Feedback is bounded pull-request feedback for a follow-up run. It is
	// untrusted input rendered apart from the wrapper's rules.
	Feedback string
	// Verification target fields are injected only for a verify run. The
	// runner checks this exact commit and never writes to the repository.
	TargetRunID      string
	TargetCommit     string
	TargetPRURL      string
	TargetPRNumber   int
	TargetBaseCommit string
	// Checks are the verify agent's effective commands, JSON-encoded into
	// AGENTARCH_VERIFY_COMMANDS. A verify run executes them; a coding run
	// renders them as acceptance criteria.
	Checks []string
	// GateCommands are the coding agent's effective gate commands,
	// JSON-encoded into AGENTARCH_GATE_COMMANDS.
	GateCommands []string
	// GateFixAttempts is the bounded in-pod gate-fix retry count, injected as
	// AGENTARCH_GATE_FIX_ATTEMPTS.
	GateFixAttempts int
	SecretName      string
	// Key is the run-scoped virtual key. The adapter writes it to the run's
	// Secret and never logs it.
	Key string
	// Claims is the signed, short-lived JWT mounted beside the key.
	Claims string
	// Model is the model the pod asks the gateway for. It becomes a span
	// attribute, so the run's trace is sliceable by model.
	Model string
	// KeyAlias is the run's virtual-key alias. It joins the pod's telemetry
	// to the LiteLLM spans for the same request.
	KeyAlias string
	// Runtime is the bundle name the definition selected.
	Runtime string
	// ConfigVersion is the factory snapshot digest the run resolved.
	ConfigVersion string
	// Instructions is the agent's prompt, carried to the pod as an
	// environment variable. Empty leaves the template's stub prompt.
	Instructions string
	// Skills are the skill names the agent selected. Empty leaves the
	// template's stub behavior.
	Skills []string
	// Lessons are the lessons selected for a coding run from the pinned
	// snapshot. The adapter JSON-encodes them into the reserved
	// AGENTARCH_LESSONS variable and only for coding runs.
	Lessons []lesson.Selected
	// SkillsConfigMap is the immutable ConfigMap mounted at /skills, already
	// pinned to the run's snapshot version.
	SkillsConfigMap string
	// MCPServers are the declared endpoints and credential slots. The adapter
	// reads the platform-owned Secrets and renders mcp.json into the run
	// Secret; the values never travel as environment entries.
	MCPServers map[string]mcpconfig.Server
	// Env is the platform-owned environment the bundle contributes.
	Env []EnvVar
	// Attributes become pod labels and OTEL_RESOURCE_ATTRIBUTES entries.
	Attributes Attributes
	// Timeout is the Sandbox's wall-clock lifetime, not the agent's execution
	// budget: the adapter only uses it for shutdownTime. The workflow adds the
	// startup budget and a scheduling margin, so a slow start never shortens
	// the execution window.
	Timeout time.Duration
}

// RunRef identifies a runtime object.
type RunRef struct {
	Namespace string
	Name      string
}

// Resources is one container's resource profile. Every field is a Kubernetes
// quantity string; an empty field is omitted.
type Resources struct {
	Requests ResourceList
	Limits   ResourceList
}

// ResourceList is one half of a resource profile.
type ResourceList struct {
	CPU              string
	Memory           string
	EphemeralStorage string
}

// RunState is the runtime phase of an agent pod. It is narrower than the
// public run status: approval and budget states belong to the control plane.
type RunState string

const (
	RunPending   RunState = "pending"
	RunRunning   RunState = "running"
	RunSucceeded RunState = "succeeded"
	RunFailed    RunState = "failed"
	RunCanceled  RunState = "canceled"
)

// Terminal reports whether the runtime state is final.
func (s RunState) Terminal() bool {
	switch s {
	case RunSucceeded, RunFailed, RunCanceled:
		return true
	default:
		return false
	}
}

// Stub is an AgentRun with no runtime behind it. Every method reports
// ErrNotImplemented instead of fabricating success.
type Stub struct{}

var _ AgentRun = Stub{}

// Create implements AgentRun.
func (Stub) Create(context.Context, RunRequest) (RunRef, error) {
	return RunRef{}, ErrNotImplemented
}

// Status implements AgentRun.
func (Stub) Status(context.Context, RunRef) (RunState, error) {
	return "", ErrNotImplemented
}

// Cancel implements AgentRun.
func (Stub) Cancel(context.Context, RunRef) error {
	return ErrNotImplemented
}

// Delete implements AgentRun.
func (Stub) Delete(context.Context, RunRef) error {
	return ErrNotImplemented
}
