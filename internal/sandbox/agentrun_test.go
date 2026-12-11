package sandbox

import (
	"context"
	"errors"
	"testing"
)

func TestStubAndModeSelection(t *testing.T) {
	var adapter AgentRun = Stub{}
	ctx := context.Background()

	if _, err := adapter.Create(ctx, RunRequest{RunID: "run-1"}); !errors.Is(err, ErrNotImplemented) {
		t.Errorf("Create error = %v, want ErrNotImplemented", err)
	}
	if _, err := adapter.Status(ctx, RunRef{Name: "pod-1"}); !errors.Is(err, ErrNotImplemented) {
		t.Errorf("Status error = %v, want ErrNotImplemented", err)
	}
	if err := adapter.Cancel(ctx, RunRef{Name: "pod-1"}); !errors.Is(err, ErrNotImplemented) {
		t.Errorf("Cancel error = %v, want ErrNotImplemented", err)
	}
	if err := adapter.Delete(ctx, RunRef{Name: "pod-1"}); !errors.Is(err, ErrNotImplemented) {
		t.Errorf("Delete error = %v, want ErrNotImplemented", err)
	}

	for _, raw := range []string{"sandbox", "kagent"} {
		if _, err := Parse(raw); err != nil {
			t.Errorf("Parse(%q) = error %v, want accepted", raw, err)
		}
	}
	for _, raw := range []string{"", "Sandbox", "kubevirt", "sandbox "} {
		if _, err := Parse(raw); err == nil {
			t.Errorf("Parse(%q) succeeded, want rejection", raw)
		}
	}
}
