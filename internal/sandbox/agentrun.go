package sandbox

import (
	"context"
	"errors"
)

// ErrNotImplemented is returned by Stub. It is never wrapped, so callers can
// test for it with errors.Is.
var ErrNotImplemented = errors.New("sandbox: runtime adapter not implemented")

// AgentRun is the runtime-neutral seam between the control plane and whichever
// sandbox runtime is selected by runtime.mode. The control plane never talks
// to agent-sandbox or kagent CRDs directly; the adapter for the selected
// runtime translates these calls. Phase 0 ships only Stub.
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

// RunRequest is the minimum a runtime adapter needs to create an agent pod.
type RunRequest struct {
	RunID     string
	Namespace string
	Image     string
	// SecretName names the Secret holding the run-scoped key and claims JWT.
	// It is a name, never the secret value.
	SecretName string
}

// RunRef identifies a runtime object.
type RunRef struct {
	Namespace string
	Name      string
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
