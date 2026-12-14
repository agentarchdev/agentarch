package workflow

import (
	"context"
	"errors"
	"testing"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

type recordingWorkflowClient struct {
	client.Client
	options []client.StartWorkflowOptions
	types   []any
	args    [][]any
	err     error
}

func (c *recordingWorkflowClient) ExecuteWorkflow(
	_ context.Context,
	options client.StartWorkflowOptions,
	workflow any,
	args ...any,
) (client.WorkflowRun, error) {
	c.options = append(c.options, options)
	c.types = append(c.types, workflow)
	c.args = append(c.args, args)
	if c.err != nil {
		return nil, c.err
	}
	return nil, nil
}

func TestLessonStarterUsesDeterministicWorkflowIDs(t *testing.T) {
	clock := &recordingWorkflowClient{}
	starter := NewLessonStarter(clock, "runs")
	if err := starter.StartLesson(context.Background(), "R-ABC"); err != nil {
		t.Fatalf("StartLesson() unexpected error: %v", err)
	}
	if err := starter.StartRetire(context.Background(), "R-ABC"); err != nil {
		t.Fatalf("StartRetire() unexpected error: %v", err)
	}
	if len(clock.options) != 2 {
		t.Fatalf("starts = %d, want 2", len(clock.options))
	}
	if clock.options[0].ID != "lesson-R-ABC" || clock.options[1].ID != "lesson-retire-R-ABC" {
		t.Fatalf("workflow ids = %q, %q", clock.options[0].ID, clock.options[1].ID)
	}
	for i, options := range clock.options {
		if options.TaskQueue != "runs" {
			t.Fatalf("start %d task queue = %q, want runs", i, options.TaskQueue)
		}
	}
	if clock.types[0] != LessonWorkflowType || clock.types[1] != LessonRetireWorkflowType {
		t.Fatalf("workflow types = %v, %v", clock.types[0], clock.types[1])
	}
	for i, args := range clock.args {
		if len(args) != 1 {
			t.Fatalf("start %d args = %v, want one input", i, args)
		}
		input, ok := args[0].(LessonWorkflowInput)
		if !ok || input.RejectionID != "R-ABC" {
			t.Fatalf("start %d input = %#v, want rejection R-ABC", i, args[0])
		}
	}
}

func TestLessonStarterTreatsAlreadyStartedAsSuccess(t *testing.T) {
	clock := &recordingWorkflowClient{err: &serviceerror.WorkflowExecutionAlreadyStarted{}}
	starter := NewLessonStarter(clock, "runs")
	if err := starter.StartLesson(context.Background(), "R-ABC"); err != nil {
		t.Fatalf("StartLesson() on already-started = %v, want nil", err)
	}
	clock.err = errors.New("temporal unavailable")
	if err := starter.StartRetire(context.Background(), "R-ABC"); err == nil {
		t.Fatal("StartRetire() ignored a Temporal failure")
	}
}

func TestLessonStarterValidatesConfiguration(t *testing.T) {
	clock := &recordingWorkflowClient{}
	for name, starter := range map[string]*LessonStarter{
		"nil starter":     nil,
		"nil client":      NewLessonStarter(nil, "runs"),
		"no task queue":   NewLessonStarter(clock, " "),
		"empty rejection": NewLessonStarter(clock, "runs"),
	} {
		t.Run(name, func(t *testing.T) {
			rejectionID := "R-ABC"
			if name == "empty rejection" {
				rejectionID = " "
			}
			if err := starter.StartLesson(context.Background(), rejectionID); err == nil {
				t.Fatal("StartLesson() accepted an invalid starter or rejection id")
			}
		})
	}
	if len(clock.options) != 0 {
		t.Fatalf("invalid starts reached Temporal: %+v", clock.options)
	}
}
