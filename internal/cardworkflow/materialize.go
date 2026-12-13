package cardworkflow

import (
	"context"
	"fmt"
	"strings"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
)

// Where a materialization ended.
const (
	// MaterializedCreated is a child card this call created.
	MaterializedCreated = "created"
	// MaterializedReused is a child card a previous attempt created, found by
	// its marker.
	MaterializedReused = "reused"
	// MaterializedNoBoard is a task left in workflow state because the
	// workspace has no board that can create issues.
	MaterializedNoBoard = "skipped_no_board"
	// MaterializedNoWriter is a task left in workflow state because the board
	// cannot create issues, only move and comment.
	MaterializedNoWriter = "skipped_no_writer"
)

// ChildMarker is the line a child issue carries and nothing else does.
//
// It is `<claim>/<task key>`: the claim is the parent card's workflow id, so
// two cards that happen to plan the same task key cannot collide, and the task
// key is stable within one plan. A retry searches for this line before it
// creates anything, which is the only duplicate protection a tracker without
// idempotency keys offers.
func ChildMarker(claimID, key string) string {
	return "Child-Key: " + claimID + "/" + key
}

// childBody is what a child issue carries: the task's own text, its acceptance
// criterion, and the marker on its own line.
func childBody(task leaderturn.Task, marker string) string {
	var body strings.Builder
	if text := strings.TrimSpace(task.Body); text != "" {
		body.WriteString(text)
	}
	if acceptance := strings.TrimSpace(task.Acceptance); acceptance != "" {
		if body.Len() > 0 {
			body.WriteString("\n\n")
		}
		body.WriteString("**Acceptance**\n\n")
		body.WriteString(acceptance)
	}
	if body.Len() > 0 {
		body.WriteString("\n\n")
	}
	body.WriteString(marker)
	return body.String()
}

// MaterializeTaskRequest asks for one plan task's card.
type MaterializeTaskRequest struct {
	Card    CardRef
	ClaimID string
	Task    leaderturn.Task
}

// MaterializeTaskResult names the card a task got.
type MaterializeTaskResult struct {
	// Item is the child's project item id, which is its card.
	Item string
	// Issue and URL name the issue behind the card.
	Issue string
	URL   string
	// Outcome is one of the Materialized* constants.
	Outcome string
	// Detail says what happened, in a sentence the card's ledger keeps.
	Detail string
}

// MaterializeTask creates one child card: an issue in the parent card's
// repository, added to the parent's project, linked under the parent's issue.
//
// A retry searches for the marker first, so a response lost after the tracker
// applied the write finds that issue instead of creating a second one. A
// child already on the project is reused; an issue created but not yet added is
// added rather than created again.
func (a *Activities) MaterializeTask(ctx context.Context, req MaterializeTaskRequest) (MaterializeTaskResult, error) {
	if a.Boards == nil {
		return MaterializeTaskResult{
			Outcome: MaterializedNoBoard,
			Detail:  "the workspace has no board resolver, so the task stays in workflow state",
		}, nil
	}
	adapter, err := a.Boards(ctx, req.Card.Workspace)
	if err != nil {
		return MaterializeTaskResult{}, err
	}
	if adapter == nil {
		return MaterializeTaskResult{
			Outcome: MaterializedNoBoard,
			Detail:  "the workspace has no board, so the task stays in workflow state",
		}, nil
	}
	writer, ok := adapter.(board.IssueWriter)
	if !ok {
		return MaterializeTaskResult{
			Outcome: MaterializedNoWriter,
			Detail:  "the board cannot create issues, so the task stays in workflow state",
		}, nil
	}

	parent := itemRef(req.Card)
	marker := ChildMarker(req.ClaimID, req.Task.Key)
	outcome := MaterializedCreated

	child, found, err := writer.FindChild(ctx, parent, marker)
	if err != nil {
		// Nothing has been mutated yet, so a failure here is retryable.
		return MaterializeTaskResult{}, err
	}
	if found {
		outcome = MaterializedReused
	} else {
		issue, err := writer.CreateIssue(ctx, parent, board.IssueDraft{
			Title:  req.Task.Title,
			Body:   childBody(req.Task, marker),
			Marker: marker,
		})
		if err != nil {
			return MaterializeTaskResult{}, err
		}
		child = board.Child{Issue: issue}
	}

	if !child.OnProject {
		item, err := writer.AddItemToProject(ctx, parent, child.Issue)
		if err != nil {
			return MaterializeTaskResult{}, err
		}
		child.Item = item
		child.OnProject = true
	}

	// Linking is idempotent at the adapter: a child already under the parent
	// is a read, not a second mutation.
	if err := writer.LinkParent(ctx, parent, child.Issue); err != nil {
		return MaterializeTaskResult{}, err
	}

	return MaterializeTaskResult{
		Item:    child.Item.Item,
		Issue:   child.Issue.ID,
		URL:     child.Issue.URL,
		Outcome: outcome,
		Detail: fmt.Sprintf("child card %s in project %s",
			firstNonEmpty(child.Issue.URL, child.Issue.ID), req.Card.Project),
	}, nil
}

// childCard is the card reference of a materialized task: the parent's
// workspace and project, and the child's own item.
func childCard(parent CardRef, item string) CardRef {
	return CardRef{Workspace: parent.Workspace, Project: parent.Project, Item: item}
}

// firstNonEmpty returns the first value that is not blank.
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
