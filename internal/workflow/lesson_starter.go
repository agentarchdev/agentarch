package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

// Workflow types and id prefixes for the lesson loop. The lesson turn and
// retirement workflows are registered by the worker in a later slice; starting
// one before it is registered leaves the execution waiting for a worker, which
// is why the pull webhook stays disabled (503) until GITHUB_PULL_WEBHOOK_SECRET
// is configured for an enabled installation.
const (
	LessonWorkflowType       = "LessonWorkflow"
	LessonRetireWorkflowType = "LessonRetireWorkflow"

	LessonWorkflowIDPrefix       = "lesson-"
	LessonRetireWorkflowIDPrefix = "lesson-retire-"
)

// LessonWorkflowInput is the input shared by both lesson-loop workflows. They
// read the durable signal and run metadata by rejection id; the workflow input
// carries no reason, token, or card body.
type LessonWorkflowInput struct {
	RejectionID string `json:"rejection_id"`
}

// LessonWorkflowID is the idempotent workflow id for one rejection's lesson
// turn.
func LessonWorkflowID(rejectionID string) string {
	return LessonWorkflowIDPrefix + strings.TrimSpace(rejectionID)
}

// LessonRetireWorkflowID is the idempotent workflow id for one rejection's
// retirement. It differs from LessonWorkflowID because submitted and dismissed
// reviews of the same review share a rejection id.
func LessonRetireWorkflowID(rejectionID string) string {
	return LessonRetireWorkflowIDPrefix + strings.TrimSpace(rejectionID)
}

// LessonStarter starts the lesson and retirement workflows through Temporal.
// A repeated start for an existing workflow id is treated as success, which is
// what lets a redelivered webhook heal a start that previously failed without
// creating a second execution.
type LessonStarter struct {
	Client    client.Client
	TaskQueue string
}

// NewLessonStarter returns a starter on taskQueue.
func NewLessonStarter(c client.Client, taskQueue string) *LessonStarter {
	return &LessonStarter{Client: c, TaskQueue: taskQueue}
}

// StartLesson starts LessonWorkflow for rejectionID.
func (s *LessonStarter) StartLesson(ctx context.Context, rejectionID string) error {
	return s.start(ctx, LessonWorkflowID(rejectionID), LessonWorkflowType, rejectionID)
}

// StartRetire starts LessonRetireWorkflow for rejectionID.
func (s *LessonStarter) StartRetire(ctx context.Context, rejectionID string) error {
	return s.start(ctx, LessonRetireWorkflowID(rejectionID), LessonRetireWorkflowType, rejectionID)
}

func (s *LessonStarter) start(ctx context.Context, workflowID, workflowType, rejectionID string) error {
	if s == nil || s.Client == nil {
		return errors.New("workflow: lesson starter has no Temporal client")
	}
	if strings.TrimSpace(s.TaskQueue) == "" {
		return errors.New("workflow: lesson starter has no task queue")
	}
	rejectionID = strings.TrimSpace(rejectionID)
	if rejectionID == "" {
		return errors.New("workflow: rejection id is required")
	}
	options := client.StartWorkflowOptions{
		ID:                    workflowID,
		TaskQueue:             s.TaskQueue,
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}
	if _, err := s.Client.ExecuteWorkflow(ctx, options, workflowType, LessonWorkflowInput{RejectionID: rejectionID}); err != nil {
		var started *serviceerror.WorkflowExecutionAlreadyStarted
		if errors.As(err, &started) {
			return nil
		}
		return fmt.Errorf("workflow: start %s %q: %w", workflowType, workflowID, err)
	}
	return nil
}
