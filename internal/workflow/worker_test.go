package workflow

import (
	"testing"

	"go.temporal.io/sdk/client"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/lessonturn"
)

// TestNewWorkerRegistersAllActivitySets guards the single task queue's
// activity namespace: every registered struct is keyed by method name, so a
// duplicate method name makes worker.New panic at control-plane startup.
func TestNewWorkerRegistersAllActivitySets(t *testing.T) {
	c, err := client.NewLazyClient(client.Options{HostPort: "127.0.0.1:7233"})
	if err != nil {
		t.Fatalf("lazy Temporal client: %v", err)
	}
	defer c.Close()

	if _, err := NewWorker(WorkerConfig{
		Client:           c,
		TaskQueue:        "registration-test",
		Activities:       &Activities{},
		CardActivities:   &cardworkflow.Activities{},
		LessonActivities: &lessonturn.Activities{},
		LessonTurn:       &lessonturn.Turn{},
	}); err != nil {
		t.Fatalf("NewWorker with all activity sets: %v", err)
	}
}
