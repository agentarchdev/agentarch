package k8s

import (
	"testing"

	"github.com/agentarchdev/agentarch/internal/sandbox"
)

func TestStateFromConditions(t *testing.T) {
	tests := []struct {
		name       string
		conditions []Condition
		want       sandbox.RunState
	}{
		{
			name: "no conditions yet",
			want: sandbox.RunPending,
		},
		{
			name:       "ready true",
			conditions: []Condition{{Type: "Ready", Status: "True", Reason: "DependenciesReady"}},
			want:       sandbox.RunRunning,
		},
		{
			name:       "finished with pod succeeded",
			conditions: []Condition{{Type: "Finished", Status: "True", Reason: "PodSucceeded"}},
			want:       sandbox.RunSucceeded,
		},
		{
			name:       "finished with pod failed",
			conditions: []Condition{{Type: "Finished", Status: "True", Reason: "PodFailed"}},
			want:       sandbox.RunFailed,
		},
		{
			name:       "suspended",
			conditions: []Condition{{Type: "Suspended", Status: "True", Reason: "NotSuspended"}},
			want:       sandbox.RunCanceled,
		},
		{
			name:       "ready false with invalid configuration",
			conditions: []Condition{{Type: "Ready", Status: "False", Reason: "InvalidConfiguration"}},
			want:       sandbox.RunFailed,
		},
		{
			name:       "ready false with multiple pods",
			conditions: []Condition{{Type: "Ready", Status: "False", Reason: "MultiplePods"}},
			want:       sandbox.RunFailed,
		},
		{
			// Phase 1 observed this exact combination. Finished must win.
			name: "ready false pod succeeded with finished true",
			conditions: []Condition{
				{Type: "Suspended", Status: "False", Reason: "NotSuspended"},
				{Type: "PodScheduled", Status: "True", Reason: "PodScheduled"},
				{Type: "Ready", Status: "False", Reason: "PodSucceeded"},
				{Type: "Finished", Status: "True", Reason: "PodSucceeded"},
			},
			want: sandbox.RunSucceeded,
		},
		{
			name:       "ready false pod succeeded without finished",
			conditions: []Condition{{Type: "Ready", Status: "False", Reason: "PodSucceeded"}},
			want:       sandbox.RunSucceeded,
		},
		{
			name:       "ready false while dependencies start",
			conditions: []Condition{{Type: "Ready", Status: "False", Reason: "DependenciesNotReady"}},
			want:       sandbox.RunPending,
		},
		{
			name: "finished wins over a later suspend condition",
			conditions: []Condition{
				{Type: "Finished", Status: "True", Reason: "PodSucceeded"},
				{Type: "Suspended", Status: "True", Reason: "Suspended"},
			},
			want: sandbox.RunSucceeded,
		},
		{
			name: "suspended wins over ready",
			conditions: []Condition{
				{Type: "Ready", Status: "True", Reason: "DependenciesReady"},
				{Type: "Suspended", Status: "True", Reason: "Suspended"},
			},
			want: sandbox.RunCanceled,
		},
		{
			name:       "finished false is not terminal",
			conditions: []Condition{{Type: "Finished", Status: "False", Reason: "Running"}},
			want:       sandbox.RunPending,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := StateFromConditions(test.conditions); got != test.want {
				t.Fatalf("StateFromConditions() = %q, want %q", got, test.want)
			}
		})
	}
}
