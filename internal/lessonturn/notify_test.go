package lessonturn

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/boardconfig"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runmeta"
)

func TestReasonlessMessageIsExact(t *testing.T) {
	want := "This card was moved back without a reason, so no lesson was recorded.\n" +
		"Add a comment or a review that says what was wrong; the next rejection can teach the squad."
	if ReasonlessMessage != want {
		t.Fatalf("ReasonlessMessage = %q, want %q", ReasonlessMessage, want)
	}
	id := "R-ABC"
	if got := ReasonlessMarker(id); got != "agentarch-rejection:R-ABC" {
		t.Fatalf("marker = %q", got)
	}
	body := ReasonlessBody(id)
	if body != want+"\n\n<!-- agentarch-rejection:R-ABC -->" {
		t.Fatalf("body = %q", body)
	}
}

func TestCommentReasonlessPostsOnceAcrossRetries(t *testing.T) {
	id := rejectionIDForTest("notify")
	card := runmeta.CardRef{Provider: "github", Project: "7", Item: "PVTI_1", URL: "https://github.com/agentarchdev/agentarch/issues/1"}
	ref := board.ItemRef{Board: card.Project, Item: card.Item}
	boardAdapter := newFakeBoard()
	boardAdapter.items[ref] = board.Item{Ref: ref, Column: "review"}
	acts := &Activities{Boards: boardResolverFor(boardAdapter, nil)}

	req := ReasonlessRequest{RejectionID: id, Workspace: testWorkspace, Card: card}
	first, err := acts.CommentReasonless(context.Background(), req)
	if err != nil {
		t.Fatalf("CommentReasonless() error: %v", err)
	}
	if first.Outcome != NotifyPosted {
		t.Fatalf("outcome = %q, want posted", first.Outcome)
	}
	// A retried activity or replay sees the marker already present on the
	// board and posts no second comment.
	second, err := acts.CommentReasonless(context.Background(), req)
	if err != nil {
		t.Fatalf("CommentReasonless(replay) error: %v", err)
	}
	if second.Outcome != NotifyPosted {
		t.Fatalf("replay outcome = %q, want posted", second.Outcome)
	}
	comments := boardAdapter.commentsFor(ref)
	if len(comments) != 1 {
		t.Fatalf("comments = %d, want exactly one: %+v", len(comments), comments)
	}
	if comments[0] != ReasonlessBody(id) {
		t.Fatalf("comment = %q, want exact reasonless body with hidden marker", comments[0])
	}
	if !strings.Contains(comments[0], "<!-- "+ReasonlessMarker(id)+" -->") {
		t.Fatalf("comment has no hidden marker: %q", comments[0])
	}
}

func TestCommentReasonlessSkipsDraftCard(t *testing.T) {
	id := rejectionIDForTest("draft")
	card := runmeta.CardRef{Provider: "github", Project: "7", Item: "PVTI_DRAFT"}
	ref := board.ItemRef{Board: card.Project, Item: card.Item}
	boardAdapter := newFakeBoard()
	boardAdapter.items[ref] = board.Item{Ref: ref, Draft: true}
	acts := &Activities{Boards: boardResolverFor(boardAdapter, nil)}
	result, err := acts.CommentReasonless(context.Background(), ReasonlessRequest{
		RejectionID: id, Workspace: testWorkspace, Card: card,
	})
	if err != nil {
		t.Fatalf("CommentReasonless() error: %v", err)
	}
	if result.Outcome != NotifySkippedDraft {
		t.Fatalf("outcome = %q, want skipped_draft", result.Outcome)
	}
	if boardAdapter.commentCalls != 0 || len(boardAdapter.commentsFor(ref)) != 0 {
		t.Fatalf("draft card was commented on: calls=%d comments=%v",
			boardAdapter.commentCalls, boardAdapter.commentsFor(ref))
	}
}

func TestCommentReasonlessSkipsNoBoardAndNoCard(t *testing.T) {
	id := rejectionIDForTest("skip")
	card := runmeta.CardRef{Provider: "github", Project: "7", Item: "PVTI_1"}

	t.Run("no board resolver", func(t *testing.T) {
		acts := &Activities{}
		result, err := acts.CommentReasonless(context.Background(), ReasonlessRequest{
			RejectionID: id, Workspace: testWorkspace, Card: card,
		})
		if err != nil {
			t.Fatalf("CommentReasonless() error: %v", err)
		}
		if result.Outcome != NotifySkippedNoBoard {
			t.Fatalf("outcome = %q, want skipped_no_board", result.Outcome)
		}
	})

	t.Run("workspace has no board", func(t *testing.T) {
		acts := &Activities{Boards: boardResolverFor(nil, boardconfig.ErrNotConfigured)}
		result, err := acts.CommentReasonless(context.Background(), ReasonlessRequest{
			RejectionID: id, Workspace: testWorkspace, Card: card,
		})
		if err != nil {
			t.Fatalf("CommentReasonless() error: %v", err)
		}
		if result.Outcome != NotifySkippedNoBoard {
			t.Fatalf("outcome = %q, want skipped_no_board", result.Outcome)
		}
	})

	t.Run("no card reference", func(t *testing.T) {
		boardAdapter := newFakeBoard()
		acts := &Activities{Boards: boardResolverFor(boardAdapter, nil)}
		result, err := acts.CommentReasonless(context.Background(), ReasonlessRequest{
			RejectionID: id, Workspace: testWorkspace,
		})
		if err != nil {
			t.Fatalf("CommentReasonless() error: %v", err)
		}
		if result.Outcome != NotifySkippedNoCard {
			t.Fatalf("outcome = %q, want skipped_no_card", result.Outcome)
		}
		if boardAdapter.readCalls != 0 || boardAdapter.commentCalls != 0 {
			t.Fatalf("no-card path touched the board: reads=%d comments=%d",
				boardAdapter.readCalls, boardAdapter.commentCalls)
		}
	})

	t.Run("missing rejection id", func(t *testing.T) {
		acts := &Activities{Boards: boardResolverFor(newFakeBoard(), nil)}
		if _, err := acts.CommentReasonless(context.Background(), ReasonlessRequest{
			RejectionID: " ", Workspace: testWorkspace, Card: card,
		}); err == nil {
			t.Fatal("CommentReasonless() accepted an empty rejection id")
		}
	})
}

func TestCommentReasonlessPropagatesBoardFailuresForRetry(t *testing.T) {
	id := rejectionIDForTest("retry")
	card := runmeta.CardRef{Provider: "github", Project: "7", Item: "PVTI_1"}
	boardAdapter := newFakeBoard()
	boardAdapter.commentErr = board.ErrUnconfirmed
	acts := &Activities{Boards: boardResolverFor(boardAdapter, nil)}
	if _, err := acts.CommentReasonless(context.Background(), ReasonlessRequest{
		RejectionID: id, Workspace: testWorkspace, Card: card,
	}); !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("CommentReasonless() error = %v, want board.ErrUnconfirmed", err)
	}
}

func rejectionIDForTest(name string) string {
	return rejection.ID(rejection.SourcePullRequestReview, "agentarchdev/agentarch#review-"+name)
}
