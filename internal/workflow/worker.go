package workflow

import (
	"errors"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/lessonturn"
	"github.com/agentarchdev/agentarch/internal/specialistworkflow"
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
	// LessonActivities, when set, registers the lesson and retirement
	// workflows and their pre-turn, turn-outcome, publish and retire
	// activities on the same task queue.
	LessonActivities *lessonturn.Activities
	// LessonTurn, when set, registers the tool-free lesson turn activity.
	// Its receiver carries only the model, key client, clock and logger.
	LessonTurn *lessonturn.Turn
	// SpecialistActivities, when set, registers the independent specialist
	// workflow and its activities on the same task queue.
	SpecialistActivities *specialistworkflow.Activities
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
	if lesson := cfg.LessonActivities; lesson != nil {
		w.RegisterWorkflow(lessonturn.LessonWorkflow)
		w.RegisterWorkflow(lessonturn.LessonRetireWorkflow)
		w.RegisterActivity(lesson)
	}
	if turn := cfg.LessonTurn; turn != nil {
		w.RegisterActivity(turn)
	}
	if specialist := cfg.SpecialistActivities; specialist != nil {
		w.RegisterWorkflow(specialistworkflow.SpecialistWorkflow)
		w.RegisterActivity(specialist)
	}
	return w, nil
}
