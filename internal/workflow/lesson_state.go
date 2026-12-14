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

// LessonStateReader answers whether a rejection's LessonWorkflow is still
// running. Retirement uses it to wait for an in-flight publish instead of
// concluding no_candidate prematurely.
type LessonStateReader struct {
	Client client.Client
}

// NewLessonStateReader returns a reader on the Temporal client.
func NewLessonStateReader(c client.Client) *LessonStateReader {
	return &LessonStateReader{Client: c}
}

// Running reports whether the lesson workflow id for rejectionID is still
// running. A workflow that does not exist (a dismissal before submission) and
// any terminal status are reported as not running. An unknown status or a
// Temporal error is returned so retirement fails closed instead of recording
// no_candidate.
func (r *LessonStateReader) Running(ctx context.Context, rejectionID string) (bool, error) {
	if r == nil || r.Client == nil {
		return false, errors.New("workflow: lesson state reader has no Temporal client")
	}
	id := strings.TrimSpace(rejectionID)
	if id == "" {
		return false, errors.New("workflow: rejection id is required")
	}
	workflowID := LessonWorkflowID(id)
	resp, err := r.Client.DescribeWorkflowExecution(ctx, workflowID, "")
	if err != nil {
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			return false, nil
		}
		return false, fmt.Errorf("workflow: describe lesson workflow %q: %w", workflowID, err)
	}
	if resp == nil || resp.WorkflowExecutionInfo == nil {
		return false, fmt.Errorf("workflow: describe lesson workflow %q returned no info", workflowID)
	}
	switch resp.WorkflowExecutionInfo.Status {
	case enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING:
		return true, nil
	case enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED,
		enumspb.WORKFLOW_EXECUTION_STATUS_FAILED,
		enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED,
		enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED,
		enumspb.WORKFLOW_EXECUTION_STATUS_CONTINUED_AS_NEW,
		enumspb.WORKFLOW_EXECUTION_STATUS_TIMED_OUT:
		return false, nil
	default:
		return false, fmt.Errorf("workflow: lesson workflow %q has unknown status %v",
			workflowID, resp.WorkflowExecutionInfo.Status)
	}
}
