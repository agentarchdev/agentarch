package k8s

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/agentarchdev/agentarch/internal/sandbox"
)

// Condition is the subset of a Kubernetes condition the adapter reads.
type Condition struct {
	Type   string
	Status string
	Reason string
}

// StateFromConditions maps a Sandbox's status conditions to a run state.
//
// Evaluation order is Finished, then Suspended, then Ready. Phase 1 observed
// the controller setting Ready=False with reason PodSucceeded in the same
// status where Finished turns True, so reading Ready first would report a
// successful exit as a failure.
func StateFromConditions(conditions []Condition) sandbox.RunState {
	if len(conditions) == 0 {
		return sandbox.RunPending
	}

	if finished, ok := find(conditions, "Finished"); ok && finished.Status == "True" {
		if finished.Reason == "PodSucceeded" {
			return sandbox.RunSucceeded
		}
		// Any other terminal reason is a failed exit, including PodFailed.
		return sandbox.RunFailed
	}

	if suspended, ok := find(conditions, "Suspended"); ok && suspended.Status == "True" {
		return sandbox.RunCanceled
	}

	if ready, ok := find(conditions, "Ready"); ok {
		switch ready.Status {
		case "True":
			return sandbox.RunRunning
		case "False":
			switch ready.Reason {
			case "InvalidConfiguration", "MultiplePods":
				return sandbox.RunFailed
			case "PodSucceeded":
				// Defensive: the same status usually carries Finished=True,
				// but a successful pod exit is never a failure.
				return sandbox.RunSucceeded
			case "PodFailed":
				return sandbox.RunFailed
			}
		}
	}

	return sandbox.RunPending
}

func find(conditions []Condition, conditionType string) (Condition, bool) {
	for i := len(conditions) - 1; i >= 0; i-- {
		if conditions[i].Type == conditionType {
			return conditions[i], true
		}
	}
	return Condition{}, false
}

// conditionsFromStatus decodes .status.conditions from an unstructured
// Sandbox. A missing or malformed list yields no conditions, which maps to
// pending.
func conditionsFromStatus(object map[string]any) ([]Condition, error) {
	raw, found, err := unstructured.NestedSlice(object, "status", "conditions")
	if err != nil {
		return nil, fmt.Errorf("sandbox status conditions: %w", err)
	}
	if !found {
		return nil, nil
	}
	conditions := make([]Condition, 0, len(raw))
	for i, entry := range raw {
		fields, ok := entry.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("sandbox status conditions[%d]: not an object", i)
		}
		condition := Condition{}
		condition.Type, _ = fields["type"].(string)
		condition.Status, _ = fields["status"].(string)
		condition.Reason, _ = fields["reason"].(string)
		conditions = append(conditions, condition)
	}
	return conditions, nil
}
