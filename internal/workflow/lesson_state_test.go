package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
)

type describeLessonClient struct {
	client.Client
	workflowID string
	runID      string
	status     enumspb.WorkflowExecutionStatus
	err        error
}

func (c *describeLessonClient) DescribeWorkflowExecution(
	_ context.Context, workflowID, runID string,
) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
	c.workflowID, c.runID = workflowID, runID
	if c.err != nil {
		return nil, c.err
	}
	return &workflowservice.DescribeWorkflowExecutionResponse{
		WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{Status: c.status},
	}, nil
}

func TestLessonStateReaderReportsRunningTerminalAndMissing(t *testing.T) {
	c := &describeLessonClient{status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING}
	reader := NewLessonStateReader(c)
	running, err := reader.Running(context.Background(), " R-ABC ")
	if err != nil {
		t.Fatalf("Running(running) unexpected error: %v", err)
	}
	if !running || c.workflowID != "lesson-R-ABC" || c.runID != "" {
		t.Fatalf("Running(running) = %v on %q/%q, want true on lesson-R-ABC", running, c.workflowID, c.runID)
	}
	for _, status := range []enumspb.WorkflowExecutionStatus{
		enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED,
		enumspb.WORKFLOW_EXECUTION_STATUS_FAILED,
		enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED,
		enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED,
		enumspb.WORKFLOW_EXECUTION_STATUS_TIMED_OUT,
		enumspb.WORKFLOW_EXECUTION_STATUS_CONTINUED_AS_NEW,
	} {
		c.status = status
		running, err := reader.Running(context.Background(), "R-ABC")
		if err != nil || running {
			t.Fatalf("Running(%v) = %v, %v; want false, nil", status, running, err)
		}
	}
	c.err = serviceerror.NewNotFound("workflow not found")
	running, err = reader.Running(context.Background(), "R-ABC")
	if err != nil || running {
		t.Fatalf("Running(missing) = %v, %v; want false, nil", running, err)
	}
}

func TestLessonStateReaderFailsClosedOnErrors(t *testing.T) {
	if _, err := NewLessonStateReader(nil).Running(context.Background(), "R-ABC"); err == nil {
		t.Fatal("Running() without a client succeeded")
	}
	if _, err := NewLessonStateReader(&describeLessonClient{}).Running(context.Background(), " "); err == nil {
		t.Fatal("Running() accepted an empty rejection id")
	}
	c := &describeLessonClient{err: errors.New("temporal unavailable")}
	if _, err := NewLessonStateReader(c).Running(context.Background(), "R-ABC"); err == nil ||
		!strings.Contains(err.Error(), "temporal unavailable") {
		t.Fatalf("Running(transport error) = %v, want the error returned", err)
	}
	c = &describeLessonClient{status: enumspb.WORKFLOW_EXECUTION_STATUS_UNSPECIFIED}
	if _, err := NewLessonStateReader(c).Running(context.Background(), "R-ABC"); err == nil {
		t.Fatal("Running(unknown status) succeeded instead of failing closed")
	}
}
