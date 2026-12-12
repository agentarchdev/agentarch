package runs

import "time"

// LifetimeMargin absorbs the two gaps between a run's create request and the
// start of its readiness clock: the CreateRun activity, which is bounded at
// two minutes by its activity options, and scheduling before the Sandbox
// reports running. A lifetime without this margin would let a slow create
// consume the agent's execution window, and a one-second timeout could expire
// the claims before startup even begins.
const LifetimeMargin = 3 * time.Minute

// SandboxLifetime is how long the Sandbox and its claims must live: the
// readiness budget, the execution window, and LifetimeMargin.
func SandboxLifetime(startup, execution time.Duration) time.Duration {
	return startup + execution + LifetimeMargin
}

// KeyLifetime adds one minute to SandboxLifetime so the revoke still
// authenticates after the pod's own deadline.
func KeyLifetime(startup, execution time.Duration) time.Duration {
	return SandboxLifetime(startup, execution) + time.Minute
}

// KeyLifetimeWithApproval extends KeyLifetime by the approval window. The key
// is minted at create, before the run waits for an approval decision, so its
// lifetime is approval.timeout_seconds + startup + timeout + 4m (the 3m
// create-and-scheduling margin plus 1m for the revoke). Without the window a
// long approval would expire the key before the pod ever runs.
func KeyLifetimeWithApproval(startup, execution, approval time.Duration) time.Duration {
	if approval < 0 {
		approval = 0
	}
	return approval + KeyLifetime(startup, execution)
}
