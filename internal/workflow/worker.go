package workflow

import (
	"errors"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
)

// WorkerConfig describes the run worker.
type WorkerConfig struct {
	Client     client.Client
	TaskQueue  string
	Activities *Activities
	// CardActivities, when set, registers the board's card workflow and its
	// activities on the same task queue. A deployment without a board leaves
	// it nil and runs only the coding workflow.
	CardActivities *cardworkflow.Activities
}

// NewWorker registers RunWorkflow and its activities on the task queue. The
// caller starts and stops it; main only does so when WORKFLOW_WORKER is true.
func NewWorker(cfg WorkerConfig) (worker.Worker, error) {
	if cfg.Client == nil {
		return nil, errors.New("workflow: worker has no Temporal client")
	}
	if cfg.TaskQueue == "" {
		return nil, errors.New("workflow: worker has no task queue")
	}
	if cfg.Activities == nil {
		return nil, errors.New("workflow: worker has no activities")
	}

	w := worker.New(cfg.Client, cfg.TaskQueue, worker.Options{})
	w.RegisterWorkflow(RunWorkflow)
	w.RegisterActivity(cfg.Activities)

	if card := cfg.CardActivities; card != nil {
		w.RegisterWorkflow(cardworkflow.CardWorkflow)
		w.RegisterActivity(card)
	}
	return w, nil
}
