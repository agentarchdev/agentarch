package cardworkflow

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
)

// Where a materialization ended.
const (
	// MaterializedCreated is a child card this call created.
	MaterializedCreated = "created"
	// MaterializedReused is a child card the card already knew about: either
	// its own record of the issue, or the marker a failed attempt left behind.
	MaterializedReused = "reused"
	// MaterializedNoBoard is a task left in workflow state because the
	// workspace has no board that can create issues.
	MaterializedNoBoard = "skipped_no_board"
	// MaterializedNoWriter is a task left in workflow state because the board
	// cannot create issues, only move and comment.
	MaterializedNoWriter = "skipped_no_writer"
)

// MarkerPrefix starts the one line that identifies a child issue.
const MarkerPrefix = "Child-Key: "

// adoptionWait is how long a create whose response was lost waits for the
// issue to become findable. GitHub's search is not immediately consistent with
// its writes, so a retry that searches too early would create a second issue.
// This is the residual window the duplicate guarantee rests on: a create whose
// response is lost and whose issue is not searchable within adoptionWait can be
// created twice.
const adoptionWait = 60 * time.Second

// adoptionPoll is how often the wait above looks for the issue.
const adoptionPoll = 5 * time.Second

// ChildMarker is the line a child issue carries and nothing else does.
//
// It is `<claim>/<task key>`: the claim is the parent card's workflow id, so
// two cards that happen to plan the same task key cannot collide, and the task
// key is a validated token (leaderturn checks it), so the marker is one line
// and the search query it feeds is well formed. A retry searches for this line
// before it creates anything, which is the only duplicate protection a tracker
// without idempotency keys offers.
// ChildMarker is the line a child issue carries and nothing else does.
//
// The first attempt keeps the original form, so every issue created before this
// slice still resolves and an installed card adopts it. A later attempt adds its
// number: a re-entered leader stage repeats its task keys, and attempt 2 must
// create its own child rather than adopt attempt 1's.
func ChildMarker(claimID string, attempt int, key string) string {
	if attempt <= 1 {
		return MarkerPrefix + claimID + "/" + key
	}
	return MarkerPrefix + claimID + "/" + strconv.Itoa(attempt) + "/" + key
}

// childBody is what a child issue carries: the task's own text, its acceptance
// criterion, and the marker on its own line.
//
// Any line in the task's own text that looks like a marker is removed, so a
// body written by a model cannot make the issue answer for another task.
func childBody(task leaderturn.Task, marker string) string {
	var body strings.Builder
	if text := stripMarkerLines(task.Body); text != "" {
		body.WriteString(text)
	}
	if acceptance := stripMarkerLines(task.Acceptance); acceptance != "" {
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

// stripMarkerLines drops marker lines from model-authored text and trims what
// is left, so the only marker on a child issue is the one the platform wrote.
func stripMarkerLines(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), MarkerPrefix) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// MaterializeTaskRequest asks for one plan task's issue.
type MaterializeTaskRequest struct {
	Card         CardRef
	ClaimID      string
	FencingToken int64
	// Attempt is the card attempt that asked for the child. It is part of the
	// marker, so a reworked card's second attempt does not adopt the child its
	// first attempt already ran.
	Attempt int
	Task    leaderturn.Task
	// KnownIssue is the issue the card already recorded for this task. When it
	// is set the activity does not touch the tracker: the id is the record.
	KnownIssue board.IssueRef
}

// MaterializeTaskResult names the issue a task got.
type MaterializeTaskResult struct {
	// Issue and URL name the issue behind the card.
	Issue string
	URL   string
	// Item is the project item the issue already is, when the search found it
	// on the parent's project. It is empty for a fresh issue, which the attach
	// step adds. Carrying it is what stops an adopted child from being added a
	// second time.
	Item string
	// OnProject reports whether Item is a project item the search found.
	OnProject bool
	// Outcome is one of the Materialized* constants.
	Outcome string
	// Detail says what happened, in a sentence the card's ledger keeps.
	Detail string
}

// MaterializeTask ensures one plan task has an issue: it adopts the id the card
// already recorded, else searches for the task's marker, else creates the
// issue.
//
// The workflow records the issue id before anything else is attempted, so a
// failure after this point retries against the id. The marker search remains
// the fallback for the one case an id cannot cover: a create whose response was
// lost. The activity then waits out GitHub's search lag for a bounded time
// (adoptionWait) before it reports the ambiguity, which is the residual window
// in which a duplicate is possible.
func (a *Activities) MaterializeTask(ctx context.Context, req MaterializeTaskRequest) (MaterializeTaskResult, error) {
	if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
		return MaterializeTaskResult{}, err
	}
	marker := ChildMarker(req.ClaimID, req.Attempt, req.Task.Key)
	if strings.TrimSpace(req.KnownIssue.ID) != "" {
		return MaterializeTaskResult{
			Issue:   req.KnownIssue.ID,
			URL:     req.KnownIssue.URL,
			Outcome: MaterializedReused,
			Detail:  "the card already recorded this task's issue " + req.KnownIssue.ID,
		}, nil
	}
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
	child, found, err := writer.FindChild(ctx, parent, marker)
	if err != nil {
		// Nothing has been mutated yet, so a failure here is retryable.
		return MaterializeTaskResult{}, err
	}
	if !found {
		issue, err := writer.CreateIssue(ctx, parent, board.IssueDraft{
			Title:  req.Task.Title,
			Body:   childBody(req.Task, marker),
			Marker: marker,
		})
		if err != nil {
			if !errors.Is(err, board.ErrUnconfirmed) {
				return MaterializeTaskResult{}, err
			}
			// The tracker may have applied the create. Wait for the issue to
			// become findable rather than creating a second one.
			child, err = awaitChild(ctx, writer, parent, marker)
			if err != nil {
				return MaterializeTaskResult{}, err
			}
			return MaterializeTaskResult{
				Issue:     child.Issue.ID,
				URL:       child.Issue.URL,
				Item:      child.Item.Item,
				OnProject: child.OnProject,
				Outcome:   MaterializedReused,
				Detail:    "adopted the issue a lost create response left behind",
			}, nil
		}
		return MaterializeTaskResult{
			Issue:   issue.ID,
			URL:     issue.URL,
			Outcome: MaterializedCreated,
			Detail:  "child card " + firstNonEmpty(issue.URL, issue.ID) + " in project " + req.Card.Project,
		}, nil
	}
	return MaterializeTaskResult{
		Issue:     child.Issue.ID,
		URL:       child.Issue.URL,
		Item:      child.Item.Item,
		OnProject: child.OnProject,
		Outcome:   MaterializedReused,
		Detail:    "found the child card already on the board: " + firstNonEmpty(child.Issue.URL, child.Issue.ID),
	}, nil
}

// awaitChild waits for a created issue to become findable, bounded by
// adoptionWait. It is the fallback for a create whose response was lost.
func awaitChild(
	ctx context.Context, writer board.IssueWriter, parent board.ItemRef, marker string,
) (board.Child, error) {
	deadline := time.Now().Add(adoptionWait)
	for {
		child, found, err := writer.FindChild(ctx, parent, marker)
		if err == nil && found {
			return child, nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return board.Child{}, fmt.Errorf(
					"%w: the created issue was not found within %s: %v", board.ErrUnconfirmed, adoptionWait, err)
			}
			return board.Child{}, fmt.Errorf(
				"%w: the created issue was not found within %s; a retry may create a second one",
				board.ErrUnconfirmed, adoptionWait)
		}
		select {
		case <-ctx.Done():
			return board.Child{}, ctx.Err()
		case <-time.After(adoptionPoll):
		}
	}
}

// AttachChildRequest asks for a child's project item.
type AttachChildRequest struct {
	Card         CardRef
	ClaimID      string
	FencingToken int64
	TaskKey      string
	// Issue is the issue the card recorded for this task.
	Issue board.IssueRef
	// KnownItem is the project item the card already recorded, or the item a
	// marker search found the issue already on. When it is set the activity
	// never adds the issue again.
	KnownItem string
	// Marker is the child issue's marker line. When the item is unknown the
	// activity searches for it before adding, which is what keeps an add whose
	// response was lost from adding the same issue twice.
	Marker string
}

// AttachChildResult names the child's card.
type AttachChildResult struct {
	// Item is the child's project item id, which is its card.
	Item string
	// Detail says what happened, in a sentence the card's ledger keeps.
	Detail string
}

// AttachChild ensures a child issue is an item of the parent's project. It
// adopts the item the card already recorded, or the item a marker search found,
// and only adds the issue when neither exists. Adding an issue that is already
// on the project is the duplicate the marker exists to prevent, so the known
// item is checked first.
//
// The link under the parent issue is a separate activity (LinkChild) on
// purpose: a link that fails must not throw away the item this activity just
// learned, because a retry would then add the issue a second time.
func (a *Activities) AttachChild(ctx context.Context, req AttachChildRequest) (AttachChildResult, error) {
	if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
		return AttachChildResult{}, err
	}
	if strings.TrimSpace(req.Issue.ID) == "" {
		return AttachChildResult{}, errors.New("cardworkflow: the child issue is missing")
	}
	if a.Boards == nil {
		return AttachChildResult{}, errors.New("cardworkflow: no board resolver")
	}
	adapter, err := a.Boards(ctx, req.Card.Workspace)
	if err != nil {
		return AttachChildResult{}, err
	}
	if adapter == nil {
		return AttachChildResult{}, errors.New("cardworkflow: the workspace has no board")
	}
	writer, ok := adapter.(board.IssueWriter)
	if !ok {
		return AttachChildResult{}, errors.New("cardworkflow: the board cannot create issues")
	}

	parent := itemRef(req.Card)
	item := board.ItemRef{Board: req.Card.Project, Item: strings.TrimSpace(req.KnownItem)}
	if item.Item == "" && strings.TrimSpace(req.Marker) != "" {
		// An add whose response was lost leaves the issue on the project with
		// no item recorded. The search is the only way to learn that, and it
		// must come before the add: adding an issue that is already on the
		// project is the duplicate this guards against.
		child, found, err := writer.FindChild(ctx, parent, req.Marker)
		if err != nil {
			return AttachChildResult{}, err
		}
		if found && child.OnProject && child.Issue.ID == req.Issue.ID {
			item = child.Item
		}
	}
	if item.Item == "" {
		added, err := writer.AddItemToProject(ctx, parent, req.Issue)
		if err != nil {
			return AttachChildResult{}, err
		}
		item = added
	}
	return AttachChildResult{
		Item: item.Item,
		Detail: fmt.Sprintf("child card %s in project %s",
			firstNonEmpty(req.Issue.URL, req.Issue.ID), req.Card.Project),
	}, nil
}

// LinkChildRequest asks for a child issue to be linked under the parent.
type LinkChildRequest struct {
	Card         CardRef
	ClaimID      string
	FencingToken int64
	TaskKey      string
	Issue        board.IssueRef
}

// LinkChild links a child issue under the parent issue. The adapter makes the
// link idempotent: a child already under the parent is a read.
func (a *Activities) LinkChild(ctx context.Context, req LinkChildRequest) (string, error) {
	if err := a.verifyFence(ctx, req.Card.Key(), req.ClaimID, req.FencingToken); err != nil {
		return "", err
	}
	if strings.TrimSpace(req.Issue.ID) == "" {
		return "", errors.New("cardworkflow: the child issue is missing")
	}
	if a.Boards == nil {
		return "", errors.New("cardworkflow: no board resolver")
	}
	adapter, err := a.Boards(ctx, req.Card.Workspace)
	if err != nil {
		return "", err
	}
	if adapter == nil {
		return "", errors.New("cardworkflow: the workspace has no board")
	}
	writer, ok := adapter.(board.IssueWriter)
	if !ok {
		return "", errors.New("cardworkflow: the board cannot create issues")
	}
	parent := itemRef(req.Card)
	if err := writer.LinkParent(ctx, parent, req.Issue); err != nil {
		return "", err
	}
	return "child " + firstNonEmpty(req.Issue.URL, req.Issue.ID) + " linked under " + parent.Item, nil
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
