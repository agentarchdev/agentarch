package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/board"
)

const (
	parentIssueOK = `{"data":{"item":{"id":"PVTI_1","project":{"id":"PVT_1","number":7},"content":{"id":"ISSUE_parent","number":12,"url":"https://example.invalid/octo/repo/issues/12","repository":{"id":"R_1","nameWithOwner":"octo/repo"}}}}}`

	createIssueOK = `{"data":{"createIssue":{"issue":{"id":"I_child","number":13,"url":"https://example.invalid/octo/repo/issues/13"}}}}`

	childIssueWithMarker = `{"data":{"node":{"id":"I_child","number":13,"url":"https://example.invalid/octo/repo/issues/13","body":"Do the thing.\n\nChild-Key: card-ws-1-7-PVTI_1/impl"}}}`

	childIssueWithoutMarker = `{"data":{"node":{"id":"I_child","number":13,"url":"https://example.invalid/octo/repo/issues/13","body":"Do the thing."}}}`

	addItemOK = `{"data":{"addProjectV2ItemById":{"item":{"id":"PVTI_child"}}}}`

	itemContentOK = `{"data":{"item":{"id":"PVTI_child","project":{"id":"PVT_1","number":7},"content":{"id":"I_child"}}}}`

	itemContentOtherContent = `{"data":{"item":{"id":"PVTI_child","project":{"id":"PVT_1","number":7},"content":{"id":"I_other"}}}}`

	itemContentOtherProject = `{"data":{"item":{"id":"PVTI_child","project":{"id":"PVT_8","number":8},"content":{"id":"I_child"}}}}`

	subIssuesNone = `{"data":{"node":{"id":"ISSUE_parent","subIssues":{"nodes":[]}}}}`

	subIssuesWithChild = `{"data":{"node":{"id":"ISSUE_parent","subIssues":{"nodes":[{"id":"I_child"}]}}}}`

	addSubIssueOK = `{"data":{"addSubIssue":{"issue":{"id":"ISSUE_parent"},"subIssue":{"id":"I_child"}}}}`

	searchWithChild = `{"data":{"search":{"nodes":[{"id":"I_child","number":13,"url":"https://example.invalid/octo/repo/issues/13","body":"Do the thing.\n\nChild-Key: card-ws-1-7-PVTI_1/impl","projectItems":{"nodes":[{"id":"PVTI_child","project":{"number":7}}]}}]}}}`

	searchWithChildOffProject = `{"data":{"search":{"nodes":[{"id":"I_child","number":13,"url":"https://example.invalid/octo/repo/issues/13","body":"Do the thing.\n\nChild-Key: card-ws-1-7-PVTI_1/impl","projectItems":{"nodes":[]}}]}}}`

	searchNearMiss = `{"data":{"search":{"nodes":[{"id":"I_other","number":14,"url":"https://example.invalid/octo/repo/issues/14","body":"Child-Key: card-ws-1-7-PVTI_1/implementation","projectItems":{"nodes":[{"id":"PVTI_other","project":{"number":7}}]}}]}}}`

	searchEmpty = `{"data":{"search":{"nodes":[]}}}`
)

const childMarker = "Child-Key: card-ws-1-7-PVTI_1/impl"

// A child issue is confirmed by reading it back for the marker: creation has no
// idempotency key, so the marker is the only thing that makes a retry safe.
func TestCreateIssueConfirmsTheMarker(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: createIssueOK},
		responseSpec{body: childIssueWithMarker},
	)
	adapter := newAdapter(t, fake, srv)

	issue, err := adapter.CreateIssue(context.Background(), testRef, board.IssueDraft{
		Title:  "Implement it",
		Body:   "Do the thing.",
		Marker: childMarker,
	})
	if err != nil {
		t.Fatalf("CreateIssue() unexpected error: %v", err)
	}
	if issue != (board.IssueRef{ID: "I_child", Number: 13, URL: "https://example.invalid/octo/repo/issues/13"}) {
		t.Fatalf("issue = %+v, want the created issue", issue)
	}

	requests := fake.captured()
	if len(requests) != 3 {
		t.Fatalf("requests = %d, want parent read, create, read-back", len(requests))
	}
	requireCall(t, requests[0], parentIssueQuery, itemVariablesFor("PVTI_1"))
	requireCall(t, requests[1], createIssueMutation, map[string]any{
		"input": map[string]any{
			"repositoryId": "R_1",
			"title":        "Implement it",
			"body":         "Do the thing.\n\n" + childMarker,
		},
	})
	requireCall(t, requests[2], childIssueQuery, map[string]any{"issue": "I_child"})
}

// A marker missing from the read-back is an unconfirmed creation, not a
// successful one: the caller must search before it creates anything else.
func TestCreateIssueMarkerMissingFromReadBack(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: createIssueOK},
		responseSpec{body: childIssueWithoutMarker},
	)
	adapter := newAdapter(t, fake, srv)

	_, err := adapter.CreateIssue(context.Background(), testRef, board.IssueDraft{
		Title:  "Implement it",
		Body:   "Do the thing.",
		Marker: childMarker,
	})
	if !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("CreateIssue() error = %v, want ErrUnconfirmed", err)
	}
}

func TestCreateIssueRequiresAMarker(t *testing.T) {
	fake, srv := newFakeServer(t, responseSpec{body: parentIssueOK})
	adapter := newAdapter(t, fake, srv)

	_, err := adapter.CreateIssue(context.Background(), testRef, board.IssueDraft{
		Title: "Implement it",
		Body:  "Do the thing.",
	})
	if !errors.Is(err, board.ErrMarkerRequired) {
		t.Fatalf("CreateIssue() error = %v, want ErrMarkerRequired", err)
	}
	if got := len(fake.captured()); got != 0 {
		t.Fatalf("requests = %d, want 0; a markerless draft must not touch the tracker", got)
	}
}

// The create response may be lost after GitHub made the issue. The adapter has
// to say so instead of returning nil, because the issue may exist.
func TestCreateIssueTimeoutIsUnconfirmed(t *testing.T) {
	_, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: createIssueOK},
	)
	adapter := newTimeoutAdapter(srv, 2)

	_, err := adapter.CreateIssue(context.Background(), testRef, board.IssueDraft{
		Title:  "Implement it",
		Body:   "Do the thing.",
		Marker: childMarker,
	})
	if !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("CreateIssue() error = %v, want ErrUnconfirmed", err)
	}
}

func TestAddItemToProjectConfirmsTheItem(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: addItemOK},
		responseSpec{body: itemContentOK},
	)
	adapter := newAdapter(t, fake, srv)

	item, err := adapter.AddItemToProject(context.Background(), testRef, board.IssueRef{ID: "I_child"})
	if err != nil {
		t.Fatalf("AddItemToProject() unexpected error: %v", err)
	}
	if item != (board.ItemRef{Board: "7", Item: "PVTI_child"}) {
		t.Fatalf("item = %+v, want the new project item", item)
	}

	requests := fake.captured()
	if len(requests) != 3 {
		t.Fatalf("requests = %d, want parent read, add, read-back", len(requests))
	}
	requireCall(t, requests[1], addItemMutation, map[string]any{
		"input": map[string]any{"projectId": "PVT_1", "contentId": "I_child"},
	})
}

func TestAddItemToProjectReadBackMismatch(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: addItemOK},
		responseSpec{body: itemContentOtherContent},
	)
	adapter := newAdapter(t, fake, srv)

	if _, err := adapter.AddItemToProject(context.Background(), testRef, board.IssueRef{ID: "I_child"}); !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("AddItemToProject() error = %v, want ErrUnconfirmed", err)
	}
}

func TestAddItemToProjectOnAnotherProject(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: addItemOK},
		responseSpec{body: itemContentOtherProject},
	)
	adapter := newAdapter(t, fake, srv)

	if _, err := adapter.AddItemToProject(context.Background(), testRef, board.IssueRef{ID: "I_child"}); !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("AddItemToProject() error = %v, want ErrUnconfirmed", err)
	}
}

func TestAddItemToProjectTimeoutIsUnconfirmed(t *testing.T) {
	_, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: addItemOK},
	)
	adapter := newTimeoutAdapter(srv, 2)

	if _, err := adapter.AddItemToProject(context.Background(), testRef, board.IssueRef{ID: "I_child"}); !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("AddItemToProject() error = %v, want ErrUnconfirmed", err)
	}
}

func TestLinkParentConfirmsTheSubIssue(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: subIssuesNone},
		responseSpec{body: addSubIssueOK},
		responseSpec{body: subIssuesWithChild},
	)
	adapter := newAdapter(t, fake, srv)

	if err := adapter.LinkParent(context.Background(), testRef, board.IssueRef{ID: "I_child"}); err != nil {
		t.Fatalf("LinkParent() unexpected error: %v", err)
	}

	requests := fake.captured()
	if len(requests) != 4 {
		t.Fatalf("requests = %d, want parent read, sub-issue read, link, read-back", len(requests))
	}
	requireCall(t, requests[2], addSubIssueMutation, map[string]any{
		"input": map[string]any{"issueId": "ISSUE_parent", "subIssueId": "I_child"},
	})
}

// A child already linked is a no-op: a retried materialization must not ask the
// tracker to link it again.
func TestLinkParentIsANoOpWhenAlreadyLinked(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: subIssuesWithChild},
	)
	adapter := newAdapter(t, fake, srv)

	if err := adapter.LinkParent(context.Background(), testRef, board.IssueRef{ID: "I_child"}); err != nil {
		t.Fatalf("LinkParent() unexpected error: %v", err)
	}
	if got := len(fake.captured()); got != 2 {
		t.Fatalf("requests = %d, want 2 reads and no mutation", got)
	}
}

func TestLinkParentUnconfirmedWhenTheLinkIsAbsent(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: subIssuesNone},
		responseSpec{body: addSubIssueOK},
		responseSpec{body: subIssuesNone},
	)
	adapter := newAdapter(t, fake, srv)

	if err := adapter.LinkParent(context.Background(), testRef, board.IssueRef{ID: "I_child"}); !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("LinkParent() error = %v, want ErrUnconfirmed", err)
	}
}

func TestLinkParentTimeoutIsUnconfirmed(t *testing.T) {
	_, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: subIssuesNone},
		responseSpec{body: addSubIssueOK},
	)
	adapter := newTimeoutAdapter(srv, 3)

	if err := adapter.LinkParent(context.Background(), testRef, board.IssueRef{ID: "I_child"}); !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("LinkParent() error = %v, want ErrUnconfirmed", err)
	}
}

func TestFindChildReturnsTheProjectItem(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: searchWithChild},
	)
	adapter := newAdapter(t, fake, srv)

	child, ok, err := adapter.FindChild(context.Background(), testRef, childMarker)
	if err != nil {
		t.Fatalf("FindChild() unexpected error: %v", err)
	}
	if !ok || !child.OnProject {
		t.Fatalf("FindChild() = %+v, %v; want a child already on the project", child, ok)
	}
	if child.Item != (board.ItemRef{Board: "7", Item: "PVTI_child"}) {
		t.Fatalf("item = %+v, want the project item", child.Item)
	}

	requests := fake.captured()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want parent read and search", len(requests))
	}
	requireCall(t, requests[1], searchIssuesQuery, map[string]any{
		"q": `repo:octo/repo in:body "` + childMarker + `"`,
	})
}

// An issue that landed but whose add did not is found as a child off the
// project, so a retry adds it instead of creating a second issue.
func TestFindChildReturnsAnIssueNotYetOnTheProject(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: searchWithChildOffProject},
	)
	adapter := newAdapter(t, fake, srv)

	child, ok, err := adapter.FindChild(context.Background(), testRef, childMarker)
	if err != nil {
		t.Fatalf("FindChild() unexpected error: %v", err)
	}
	if !ok || child.OnProject {
		t.Fatalf("FindChild() = %+v, %v; want a child whose item is missing", child, ok)
	}
	if child.Issue.ID != "I_child" {
		t.Fatalf("issue = %+v, want the issue the marker named", child.Issue)
	}
}

// A child key that extends another (impl against implementation) is a different
// task, so a substring match would materialize the wrong card.
func TestFindChildIgnoresANearMiss(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: searchNearMiss},
	)
	adapter := newAdapter(t, fake, srv)

	child, ok, err := adapter.FindChild(context.Background(), testRef, childMarker)
	if err != nil {
		t.Fatalf("FindChild() unexpected error: %v", err)
	}
	if ok {
		t.Fatalf("FindChild() = %+v, true; want no child for a marker that only prefixes another", child)
	}
}

func TestFindChildEmptySearch(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{body: searchEmpty},
	)
	adapter := newAdapter(t, fake, srv)

	if _, ok, err := adapter.FindChild(context.Background(), testRef, childMarker); err != nil || ok {
		t.Fatalf("FindChild() = %v, %v; want an absent child and no error", ok, err)
	}
}

func TestFindChildRequiresAMarker(t *testing.T) {
	fake, srv := newFakeServer(t, responseSpec{body: parentIssueOK})
	adapter := newAdapter(t, fake, srv)

	if _, _, err := adapter.FindChild(context.Background(), testRef, " "); !errors.Is(err, board.ErrMarkerRequired) {
		t.Fatalf("FindChild() error = %v, want ErrMarkerRequired", err)
	}
}

// A read that fails before anything is mutated stays retryable.
func TestFindChildSearchFailureIsRetryable(t *testing.T) {
	_, srv := newFakeServer(t,
		responseSpec{body: parentIssueOK},
		responseSpec{status: http.StatusBadGateway, body: `upstream`},
	)
	adapter := newAdapter(t, nil, srv)

	_, _, err := adapter.FindChild(context.Background(), testRef, childMarker)
	if err == nil {
		t.Fatal("FindChild() error = nil, want an error")
	}
	if errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("FindChild() error = %v, want a plain retryable error", err)
	}
}

// The search query carries the marker quoted, so a tracker's punctuation rules
// cannot split it into separate terms.
func TestCarriesMarkerMatchesWholeLines(t *testing.T) {
	body := "Do the thing.\n\n" + childMarker + "\nMore text."
	if !carriesMarker(body, childMarker) {
		t.Fatal("carriesMarker() = false, want true for a marker on its own line")
	}
	if carriesMarker("Child-Key: card-ws-1-7-PVTI_1/implementation", childMarker) {
		t.Fatal("carriesMarker() = true for a marker that only prefixes another key")
	}
	if carriesMarker("See also "+childMarker, childMarker) {
		t.Fatal("carriesMarker() = true for a marker inside a sentence")
	}
}

func TestIssueWriterVariablesRoundTrip(t *testing.T) {
	// The variable structs are unexported, so this asserts the JSON shapes the
	// adapter sends rather than the structs themselves: a rename that keeps
	// compiling but changes a key must fail here.
	cases := []struct {
		name string
		in   any
		want string
	}{
		{
			name: "create issue",
			in: func() any {
				var v createIssueVariables
				v.Input.RepositoryID = "R_1"
				v.Input.Title = "t"
				v.Input.Body = "b"
				return v
			}(),
			want: `{"input":{"repositoryId":"R_1","title":"t","body":"b"}}`,
		},
		{
			name: "add item",
			in: func() any {
				var v addItemVariables
				v.Input.ProjectID = "PVT_1"
				v.Input.ContentID = "I_child"
				return v
			}(),
			want: `{"input":{"projectId":"PVT_1","contentId":"I_child"}}`,
		},
		{
			name: "add sub-issue",
			in: func() any {
				var v addSubIssueVariables
				v.Input.IssueID = "ISSUE_parent"
				v.Input.SubIssueID = "I_child"
				return v
			}(),
			want: `{"input":{"issueId":"ISSUE_parent","subIssueId":"I_child"}}`,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := json.Marshal(tt.in)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var got any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			var want any
			if err := json.Unmarshal([]byte(tt.want), &want); err != nil {
				t.Fatalf("unmarshal want: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("variables = %s, want %s", raw, tt.want)
			}
		})
	}
}

// The model writes the body, the platform owns the marker. A marker line the
// model invented names a key the card does not know, so it is dropped rather
// than left beside the real one: a body with two markers would identify two
// children.
func TestWithMarkerReplacesAModelWrittenMarker(t *testing.T) {
	body := "Do the thing.\n\nChild-Key: another-card/impl\nMore detail."
	got := withMarker(body, childMarker)

	if strings.Contains(got, "another-card/impl") {
		t.Fatalf("withMarker() = %q, want the model's marker dropped", got)
	}
	if count := strings.Count(got, "Child-Key: "); count != 1 {
		t.Fatalf("withMarker() = %q, has %d markers, want exactly 1", got, count)
	}
	if !carriesMarker(got, childMarker) {
		t.Fatalf("withMarker() = %q, want it to carry %q", got, childMarker)
	}
	if !strings.HasPrefix(got, "Do the thing.") || !strings.Contains(got, "More detail.") {
		t.Fatalf("withMarker() = %q, want the model's text kept", got)
	}
}

// A body that is nothing but a marker line leaves the platform's marker alone.
func TestWithMarkerOnAMarkerOnlyBody(t *testing.T) {
	got := withMarker("Child-Key: another-card/impl\n", childMarker)
	if got != childMarker {
		t.Fatalf("withMarker() = %q, want just %q", got, childMarker)
	}
}
