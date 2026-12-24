package steering

import "go.temporal.io/sdk/workflow"

// getVersion is workflow.GetVersion, overridable in tests to prove the replay
// gate's legacy branch the same way cardworkflow tests do.
var getVersion = workflow.GetVersion

// SteeringEnabled reports the version gate answer. A history recorded before
// the gate returns DefaultVersion and takes the legacy branch (no steering
// signal handling); a fresh execution records v1 and may accept steering.
func SteeringEnabled(ctx workflow.Context) bool {
	return getVersion(ctx, VersionGateID, workflow.DefaultVersion, 1) >= 1
}
