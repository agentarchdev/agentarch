package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/board/github"
)

// The adapter and the stub have to agree on the wire: the stub is what the
// demo and the acceptance run point a real platform at, so a query the adapter
// makes and the stub does not answer would only surface as an unconfirmed
// mutation at run time.
func TestAdapterRoundTripsChildCardsThroughTheStub(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := newState(7, itemNodeID)
	server := httptest.NewServer(newHandler(logger, st))
	t.Cleanup(server.Close)

	adapter := github.New(github.Config{Endpoint: server.URL + "/graphql", Token: "test"}, server.Client())
	ctx := context.Background()
	parent := board.ItemRef{Board: "7", Item: itemNodeID}
	marker := "Child-Key: card-ws-7-" + itemNodeID + "/impl"

	// Nothing is created yet.
	if _, found, err := adapter.FindChild(ctx, parent, marker); err != nil || found {
		t.Fatalf("FindChild() before create = (%v, %v), want a miss", found, err)
	}

	issue, err := adapter.CreateIssue(ctx, parent, board.IssueDraft{
		Title:  "Implement it",
		Body:   "The task body.\n\n" + marker,
		Marker: marker,
	})
	if err != nil {
		t.Fatalf("CreateIssue() unexpected error: %v", err)
	}
	if issue.ID == "" || issue.URL == "" || issue.Number == 0 {
		t.Fatalf("CreateIssue() = %+v, want a number, id and url", issue)
	}

	// The retry that lost the response finds what the first attempt made.
	found, ok, err := adapter.FindChild(ctx, parent, marker)
	if err != nil || !ok {
		t.Fatalf("FindChild() after create = (%v, %v), want the issue", ok, err)
	}
	if found.Issue.ID != issue.ID {
		t.Fatalf("FindChild() issue = %q, want the created issue %q", found.Issue.ID, issue.ID)
	}
	if found.OnProject {
		t.Fatalf("FindChild() = %+v, want the issue off the project before the add", found)
	}

	item, err := adapter.AddItemToProject(ctx, parent, issue)
	if err != nil {
		t.Fatalf("AddItemToProject() unexpected error: %v", err)
	}
	if item.Board != "7" || item.Item == "" {
		t.Fatalf("AddItemToProject() = %+v, want a project item", item)
	}

	if err := adapter.LinkParent(ctx, parent, issue); err != nil {
		t.Fatalf("LinkParent() unexpected error: %v", err)
	}
	// Linking again is a no-op, not a second link.
	if err := adapter.LinkParent(ctx, parent, issue); err != nil {
		t.Fatalf("LinkParent() retry unexpected error: %v", err)
	}

	found, ok, err = adapter.FindChild(ctx, parent, marker)
	if err != nil || !ok {
		t.Fatalf("FindChild() after add = (%v, %v), want the issue", ok, err)
	}
	if !found.OnProject || found.Item.Item != item.Item {
		t.Fatalf("FindChild() = %+v, want the issue on the project at %q", found, item.Item)
	}

	st.mu.Lock()
	created := len(st.children)
	linked := len(st.linked)
	st.mu.Unlock()
	if created != 1 {
		t.Fatalf("stub created %d issues, want one", created)
	}
	if linked != 1 {
		t.Fatalf("stub linked %d issues, want one", linked)
	}

	// A near-miss marker must not be mistaken for this child: the search is
	// fuzzy, the line check is not.
	if _, ok, err := adapter.FindChild(ctx, parent, marker+"-extra"); err != nil || ok {
		t.Fatalf("FindChild() near miss = (%v, %v), want a miss", ok, err)
	}
}

// A stub-side failure is retryable rather than confirmed: the adapter reports
// ErrUnconfirmed only when it cannot tell what happened.
func TestAdapterReportsAStubFaultAsRetryable(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := newState(7, itemNodeID)
	server := httptest.NewServer(newHandler(logger, st))
	t.Cleanup(server.Close)

	adapter := github.New(github.Config{Endpoint: server.URL + "/graphql", Token: "test"}, server.Client())
	parent := board.ItemRef{Board: "7", Item: itemNodeID}
	marker := "Child-Key: card-ws-7-" + itemNodeID + "/impl"

	st.mu.Lock()
	st.faults["create_issue"] = fault{code: 500, times: 1}
	st.mu.Unlock()
	_, err := adapter.CreateIssue(context.Background(), parent, board.IssueDraft{
		Title:  "Implement it",
		Body:   marker,
		Marker: marker,
	})
	if err == nil {
		t.Fatal("CreateIssue() = nil error, want the injected failure")
	}
	if errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("CreateIssue() = %v, want a retryable failure, not ErrUnconfirmed", err)
	}
}
