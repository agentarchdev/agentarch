package github

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
)

const (
	projectItemTodo = `{"data":{"item":{"id":"PVTI_1","project":{"id":"PVT_1","number":7,"field":{"id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo"},{"id":"opt_done","name":"Done"}]}},"fieldValueByName":{"name":"Todo","optionId":"opt_todo"},"content":{"comments":{"totalCount":2}}}}}`

	projectItemDone = `{"data":{"item":{"id":"PVTI_1","project":{"id":"PVT_1","number":7,"field":{"id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo"},{"id":"opt_done","name":"Done"}]}},"fieldValueByName":{"name":"Done","optionId":"opt_done"},"content":{"comments":{"totalCount":2}}}}}`

	projectItemDuplicateOptions = `{"data":{"item":{"id":"PVTI_1","project":{"id":"PVT_1","number":7,"field":{"id":"F_status","name":"Status","options":[{"id":"opt_a","name":"Done"},{"id":"opt_b","name":"Done"}]}},"fieldValueByName":{"name":"Todo","optionId":"opt_todo"},"content":{"comments":{"totalCount":2}}}}}`

	projectItemOtherBoard = `{"data":{"item":{"id":"PVTI_1","project":{"id":"PVT_8","number":8,"field":{"id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo"}]}},"fieldValueByName":{"name":"Todo","optionId":"opt_todo"},"content":{"comments":{"totalCount":0}}}}}`

	projectItemNull = `{"data":{"item":null}}`

	// A draft issue is a card that lives only on the project: the content
	// node has a type but no issue id and no comments connection.
	projectItemDraft = `{"data":{"item":{"id":"PVTI_1","project":{"id":"PVT_1","number":7,"field":{"id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo"},{"id":"opt_review","name":"Review"}]}},"fieldValueByName":{"name":"Todo","optionId":"opt_todo"},"content":{"__typename":"ProjectV2DraftIssue"}}}}`

	updateFieldOK = `{"data":{"updateProjectV2ItemFieldValue":{"projectV2Item":{"id":"PVTI_1"}}}}`

	commentsNone = `{"data":{"item":{"id":"PVTI_1","project":{"id":"PVT_1","number":7},"content":{"id":"I_1","comments":{"nodes":[]}}}}}`

	commentsWithMarker = `{"data":{"item":{"id":"PVTI_1","project":{"id":"PVT_1","number":7},"content":{"id":"I_1","comments":{"nodes":[{"id":"C_1","body":"handoff for run-1"}]}}}}}`

	addCommentOK = `{"data":{"addComment":{"commentEdge":{"node":{"id":"C_2"}}}}}`

	graphqlError = `{"errors":[{"message":"boom"}]}`
)

// The query documents are duplicated here on purpose: the tests assert the
// adapter sends exactly this text, so a change to the adapter's constants
// cannot silently change the fixtures too.
const (
	wantProjectItemQuery = `query ProjectItem($item: ID!) {
  item: node(id: $item) {
    ... on ProjectV2Item {
      id
      project {
        id
        number
        field(name: "Status") {
          ... on ProjectV2SingleSelectField {
            id
            name
            options {
              id
              name
            }
          }
        }
      }
      fieldValueByName(name: "Status") {
        ... on ProjectV2ItemFieldSingleSelectValue {
          name
          optionId
        }
      }
      content {
        __typename
        ... on Issue {
          comments(first: 1) {
            totalCount
          }
        }
        ... on PullRequest {
          comments(first: 1) {
            totalCount
          }
        }
      }
    }
  }
}`

	wantItemCommentsQuery = `query ItemComments($item: ID!) {
  item: node(id: $item) {
    ... on ProjectV2Item {
      id
      project {
        id
        number
      }
      content {
        ... on Issue {
          id
          comments(first: 100) {
            nodes {
              id
              body
            }
          }
        }
        ... on PullRequest {
          id
          comments(first: 100) {
            nodes {
              id
              body
            }
          }
        }
      }
    }
  }
}`

	wantUpdateFieldMutation = `mutation UpdateField($input: UpdateProjectV2ItemFieldValueInput!) {
  updateProjectV2ItemFieldValue(input: $input) {
    projectV2Item {
      id
    }
  }
}`

	wantAddCommentMutation = `mutation AddComment($input: AddCommentInput!) {
  addComment(input: $input) {
    commentEdge {
      node {
        id
      }
    }
  }
}`
)

var testRef = board.ItemRef{Board: "7", Item: "PVTI_1"}

type gqlRequest struct {
	Query     string          `json:"query"`
	Variables json.RawMessage `json:"variables"`
}

type capturedRequest struct {
	gql    gqlRequest
	header http.Header
}

type responseSpec struct {
	status  int
	body    string
	headers map[string]string
}

type fakeServer struct {
	t         *testing.T
	mu        sync.Mutex
	responses []responseSpec
	requests  []capturedRequest
}

func newFakeServer(t *testing.T, responses ...responseSpec) (*fakeServer, *httptest.Server) {
	t.Helper()
	fake := &fakeServer{t: t, responses: responses}
	srv := httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(srv.Close)
	return fake, srv
}

func (f *fakeServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	raw, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("read request body: %v", err)
	}
	var gql gqlRequest
	if err := json.Unmarshal(raw, &gql); err != nil {
		f.t.Errorf("decode request body: %v", err)
	}
	f.requests = append(f.requests, capturedRequest{gql: gql, header: r.Header.Clone()})

	if len(f.requests) > len(f.responses) {
		f.t.Errorf("request %d has no scripted response", len(f.requests))
		http.Error(w, "unexpected request", http.StatusInternalServerError)
		return
	}
	spec := f.responses[len(f.requests)-1]
	if spec.status == 0 {
		spec.status = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	for name, value := range spec.headers {
		w.Header().Set(name, value)
	}
	w.WriteHeader(spec.status)
	_, _ = io.WriteString(w, spec.body)
}

func (f *fakeServer) captured() []capturedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]capturedRequest(nil), f.requests...)
}

func newAdapter(t *testing.T, fake *fakeServer, srv *httptest.Server) *Adapter {
	t.Helper()
	return New(Config{Endpoint: srv.URL, Token: "token-1"}, srv.Client())
}

func requireCall(t *testing.T, got capturedRequest, wantQuery string, wantVariables any) {
	t.Helper()
	if got.gql.Query != wantQuery {
		t.Fatalf("query =\n%s\nwant\n%s", got.gql.Query, wantQuery)
	}
	var variables any
	if len(got.gql.Variables) > 0 {
		if err := json.Unmarshal(got.gql.Variables, &variables); err != nil {
			t.Fatalf("decode variables: %v", err)
		}
	}
	if !reflect.DeepEqual(variables, wantVariables) {
		t.Fatalf("variables = %#v, want %#v", variables, wantVariables)
	}
}

func itemVariablesFor(item string) map[string]any {
	return map[string]any{"item": item}
}

func TestRead(t *testing.T) {
	fake, srv := newFakeServer(t, responseSpec{body: projectItemTodo})
	adapter := newAdapter(t, fake, srv)

	item, err := adapter.Read(context.Background(), testRef)
	if err != nil {
		t.Fatalf("Read() unexpected error: %v", err)
	}
	if item.Column != "Todo" {
		t.Fatalf("Read() column = %q, want Todo", item.Column)
	}
	if !item.HasComment {
		t.Fatal("Read() HasComment = false, want true")
	}

	requests := fake.captured()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	requireCall(t, requests[0], wantProjectItemQuery, itemVariablesFor("PVTI_1"))

	header := requests[0].header
	if got := header.Get("X-GitHub-Api-Version"); got != apiVersion {
		t.Fatalf("X-GitHub-Api-Version = %q, want %q", got, apiVersion)
	}
	if got := header.Get("Authorization"); got != "Bearer token-1" {
		t.Fatalf("Authorization = %q, want the configured token", got)
	}
}

const projectCardWithRepository = `{"data":{"item":{"id":"PVTI_1","project":{"id":"PVT_1","number":7},"content":{"title":"Fix docs","body":"Review the docs","url":"https://github.com/repocompanion/site/issues/3","repository":{"nameWithOwner":"repocompanion/site"}}}}}`

func TestReadCardReturnsTheRepository(t *testing.T) {
	fake, srv := newFakeServer(t, responseSpec{body: projectCardWithRepository})
	adapter := newAdapter(t, fake, srv)

	card, err := adapter.ReadCard(context.Background(), testRef)
	if err != nil {
		t.Fatalf("ReadCard() unexpected error: %v", err)
	}
	if card.Title != "Fix docs" || card.Body != "Review the docs" ||
		card.Repository != "repocompanion/site" {
		t.Fatalf("ReadCard() = %+v, want title, body, and repository", card)
	}
	requests := fake.captured()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	if !strings.Contains(requests[0].gql.Query, "repository {") ||
		!strings.Contains(requests[0].gql.Query, "nameWithOwner") {
		t.Fatalf("query does not request repository:\n%s", requests[0].gql.Query)
	}
}

// A draft issue has no issue behind it, so Read reports it: the handoff uses
// that to refuse before moving a card it could never comment on.
func TestReadReportsADraftIssue(t *testing.T) {
	fake, srv := newFakeServer(t, responseSpec{body: projectItemDraft})
	adapter := newAdapter(t, fake, srv)

	item, err := adapter.Read(context.Background(), testRef)
	if err != nil {
		t.Fatalf("Read() unexpected error: %v", err)
	}
	if !item.Draft {
		t.Fatal("Read() Draft = false, want true for a project draft issue")
	}
	if item.HasComment {
		t.Fatal("Read() HasComment = true, want false for a draft issue")
	}

	requests := fake.captured()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	requireCall(t, requests[0], wantProjectItemQuery, itemVariablesFor("PVTI_1"))
}

func TestMoveResolvesTheOptionAndConfirmsReadBack(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: projectItemTodo},
		responseSpec{body: updateFieldOK},
		responseSpec{body: projectItemDone},
	)
	adapter := newAdapter(t, fake, srv)

	if err := adapter.Move(context.Background(), testRef, "Done"); err != nil {
		t.Fatalf("Move() unexpected error: %v", err)
	}

	requests := fake.captured()
	if len(requests) != 3 {
		t.Fatalf("requests = %d, want 3", len(requests))
	}
	requireCall(t, requests[0], wantProjectItemQuery, itemVariablesFor("PVTI_1"))
	requireCall(t, requests[1], wantUpdateFieldMutation, map[string]any{
		"input": map[string]any{
			"projectId": "PVT_1",
			"itemId":    "PVTI_1",
			"fieldId":   "F_status",
			"value":     map[string]any{"singleSelectOptionId": "opt_done"},
		},
	})
	requireCall(t, requests[2], wantProjectItemQuery, itemVariablesFor("PVTI_1"))
}

func TestResolveColumnsMapsNamesToOptionIDs(t *testing.T) {
	fake, srv := newFakeServer(t, responseSpec{body: projectItemTodo})
	adapter := newAdapter(t, fake, srv)

	resolved, err := adapter.ResolveColumns(context.Background(), testRef, []string{"Todo", "Done"})
	if err != nil {
		t.Fatalf("ResolveColumns() unexpected error: %v", err)
	}
	want := map[string]string{"Todo": "opt_todo", "Done": "opt_done"}
	if !reflect.DeepEqual(resolved, want) {
		t.Fatalf("resolved = %+v, want %+v", resolved, want)
	}
	requests := fake.captured()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	requireCall(t, requests[0], wantProjectItemQuery, itemVariablesFor("PVTI_1"))
}

func TestResolveColumnsUnknownColumn(t *testing.T) {
	fake, srv := newFakeServer(t, responseSpec{body: projectItemTodo})
	adapter := newAdapter(t, fake, srv)

	if _, err := adapter.ResolveColumns(context.Background(), testRef, []string{"Blocked"}); !errors.Is(err, board.ErrColumnAbsent) {
		t.Fatalf("ResolveColumns() error = %v, want ErrColumnAbsent", err)
	}
}

func TestMoveUnknownColumn(t *testing.T) {
	fake, srv := newFakeServer(t, responseSpec{body: projectItemTodo})
	adapter := newAdapter(t, fake, srv)

	err := adapter.Move(context.Background(), testRef, "Blocked")
	if !errors.Is(err, board.ErrColumnAbsent) {
		t.Fatalf("Move() error = %v, want ErrColumnAbsent", err)
	}
	if got := len(fake.captured()); got != 1 {
		t.Fatalf("requests = %d, want 1; an unknown column must not mutate", got)
	}
}

func TestMoveDuplicateColumnNames(t *testing.T) {
	fake, srv := newFakeServer(t, responseSpec{body: projectItemDuplicateOptions})
	adapter := newAdapter(t, fake, srv)

	err := adapter.Move(context.Background(), testRef, "Done")
	if !errors.Is(err, board.ErrColumnAbsent) {
		t.Fatalf("Move() error = %v, want ErrColumnAbsent for an ambiguous column", err)
	}
	if got := len(fake.captured()); got != 1 {
		t.Fatalf("requests = %d, want 1; an ambiguous column must not mutate", got)
	}
}

func TestMoveReadBackMismatch(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: projectItemTodo},
		responseSpec{body: updateFieldOK},
		responseSpec{body: projectItemTodo},
	)
	adapter := newAdapter(t, fake, srv)

	err := adapter.Move(context.Background(), testRef, "Done")
	if !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("Move() error = %v, want ErrUnconfirmed when the read-back differs", err)
	}
}

func TestMoveItemAbsent(t *testing.T) {
	fake, srv := newFakeServer(t, responseSpec{body: projectItemNull})
	adapter := newAdapter(t, fake, srv)

	if err := adapter.Move(context.Background(), testRef, "Done"); !errors.Is(err, board.ErrItemAbsent) {
		t.Fatalf("Move() error = %v, want ErrItemAbsent", err)
	}
}

func TestMoveItemOnAnotherBoard(t *testing.T) {
	fake, srv := newFakeServer(t, responseSpec{body: projectItemOtherBoard})
	adapter := newAdapter(t, fake, srv)

	if err := adapter.Move(context.Background(), testRef, "Done"); !errors.Is(err, board.ErrItemAbsent) {
		t.Fatalf("Move() error = %v, want ErrItemAbsent when the item belongs to another project", err)
	}
}

func TestCommentSkipsWhenMarkerIsPresent(t *testing.T) {
	fake, srv := newFakeServer(t, responseSpec{body: commentsWithMarker})
	adapter := newAdapter(t, fake, srv)

	if err := adapter.Comment(context.Background(), testRef, "handoff for run-1", "run-1"); err != nil {
		t.Fatalf("Comment() unexpected error: %v", err)
	}
	requests := fake.captured()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1; an existing marker must not post again", len(requests))
	}
	requireCall(t, requests[0], wantItemCommentsQuery, itemVariablesFor("PVTI_1"))
}

func TestCommentPostsThenConfirmsMarker(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: commentsNone},
		responseSpec{body: addCommentOK},
		responseSpec{body: commentsWithMarker},
	)
	adapter := newAdapter(t, fake, srv)

	if err := adapter.Comment(context.Background(), testRef, "handoff for run-1", "run-1"); err != nil {
		t.Fatalf("Comment() unexpected error: %v", err)
	}
	requests := fake.captured()
	if len(requests) != 3 {
		t.Fatalf("requests = %d, want 3", len(requests))
	}
	requireCall(t, requests[0], wantItemCommentsQuery, itemVariablesFor("PVTI_1"))
	requireCall(t, requests[1], wantAddCommentMutation, map[string]any{
		"input": map[string]any{"subjectId": "I_1", "body": "handoff for run-1"},
	})
	requireCall(t, requests[2], wantItemCommentsQuery, itemVariablesFor("PVTI_1"))
}

func TestCommentMissingReadBack(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: commentsNone},
		responseSpec{body: addCommentOK},
		responseSpec{body: commentsNone},
	)
	adapter := newAdapter(t, fake, srv)

	err := adapter.Comment(context.Background(), testRef, "handoff for run-1", "run-1")
	if !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("Comment() error = %v, want ErrUnconfirmed when the marker is absent after posting", err)
	}
}

func TestMutationAmbiguousResponsesAreUnconfirmed(t *testing.T) {
	tests := []struct {
		name      string
		responses []responseSpec
	}{
		{
			name: "bad gateway",
			responses: []responseSpec{
				{body: projectItemTodo},
				{status: http.StatusBadGateway, body: `upstream`},
			},
		},
		{
			name: "gateway timeout",
			responses: []responseSpec{
				{body: projectItemTodo},
				{status: http.StatusGatewayTimeout, body: `timeout`},
			},
		},
		{
			name: "graphql error",
			responses: []responseSpec{
				{body: projectItemTodo},
				{body: graphqlError},
			},
		},
		{
			name: "empty response",
			responses: []responseSpec{
				{body: projectItemTodo},
				{body: `{"data":null}`},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake, srv := newFakeServer(t, tt.responses...)
			adapter := newAdapter(t, fake, srv)

			if err := adapter.Move(context.Background(), testRef, "Done"); !errors.Is(err, board.ErrUnconfirmed) {
				t.Fatalf("Move() error = %v, want ErrUnconfirmed", err)
			}
		})
	}
}

// A read never mutated anything, so the same ambiguous responses stay plain
// and retryable. The run's error must not claim an unconfirmed move.
func TestReadFailuresStayRetryable(t *testing.T) {
	tests := []struct {
		name      string
		responses []responseSpec
	}{
		{
			name:      "bad gateway",
			responses: []responseSpec{{status: http.StatusBadGateway, body: `upstream`}},
		},
		{
			name:      "gateway timeout",
			responses: []responseSpec{{status: http.StatusGatewayTimeout, body: `timeout`}},
		},
		{
			name:      "graphql error",
			responses: []responseSpec{{body: graphqlError}},
		},
		{
			name:      "empty response",
			responses: []responseSpec{{body: `{"data":null}`}},
		},
		{
			name:      "malformed envelope",
			responses: []responseSpec{{body: `not json`}},
		},
		{
			name:      "malformed data",
			responses: []responseSpec{{body: `{"data":{"item":"not-an-object"}}`}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake, srv := newFakeServer(t, tt.responses...)
			adapter := newAdapter(t, fake, srv)

			_, err := adapter.Read(context.Background(), testRef)
			if err == nil {
				t.Fatal("Read() error = nil, want an error")
			}
			if errors.Is(err, board.ErrUnconfirmed) {
				t.Fatalf("Read() error = %v, want a plain retryable error", err)
			}
		})
	}
}

// timeoutTransport fails the nth request with a client timeout so a test can
// time out one step of a multi-call operation.
type timeoutTransport struct {
	base      http.RoundTripper
	timeoutAt int
	calls     int
}

func (t *timeoutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.calls++
	if t.calls == t.timeoutAt {
		return nil, timeoutError{}
	}
	return t.base.RoundTrip(req)
}

func newTimeoutAdapter(srv *httptest.Server, timeoutAt int) *Adapter {
	return New(
		Config{Endpoint: srv.URL, Token: "token-1"},
		&http.Client{Transport: &timeoutTransport{base: srv.Client().Transport, timeoutAt: timeoutAt}},
	)
}

type timeoutDoer struct{}

func (timeoutDoer) Do(*http.Request) (*http.Response, error) {
	return nil, timeoutError{}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestReadTimeoutIsRetryable(t *testing.T) {
	adapter := New(Config{Endpoint: "https://example.invalid/graphql"}, timeoutDoer{})

	_, err := adapter.Read(context.Background(), testRef)
	if err == nil {
		t.Fatal("Read() error = nil, want an error")
	}
	if errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("Read() error = %v, want a plain retryable error for a client timeout", err)
	}
}

func TestMutationTimeoutIsUnconfirmed(t *testing.T) {
	t.Run("move mutation", func(t *testing.T) {
		_, srv := newFakeServer(t, responseSpec{body: projectItemTodo})
		adapter := newTimeoutAdapter(srv, 2)

		if err := adapter.Move(context.Background(), testRef, "Done"); !errors.Is(err, board.ErrUnconfirmed) {
			t.Fatalf("Move() error = %v, want ErrUnconfirmed when the mutation times out", err)
		}
	})

	t.Run("move read-back", func(t *testing.T) {
		_, srv := newFakeServer(t,
			responseSpec{body: projectItemTodo},
			responseSpec{body: updateFieldOK},
		)
		adapter := newTimeoutAdapter(srv, 3)

		if err := adapter.Move(context.Background(), testRef, "Done"); !errors.Is(err, board.ErrUnconfirmed) {
			t.Fatalf("Move() error = %v, want ErrUnconfirmed when the read-back times out", err)
		}
	})

	t.Run("comment confirmation read", func(t *testing.T) {
		_, srv := newFakeServer(t,
			responseSpec{body: commentsNone},
			responseSpec{body: addCommentOK},
		)
		adapter := newTimeoutAdapter(srv, 3)

		if err := adapter.Comment(context.Background(), testRef, "handoff for run-1", "run-1"); !errors.Is(err, board.ErrUnconfirmed) {
			t.Fatalf("Comment() error = %v, want ErrUnconfirmed when the confirmation read times out", err)
		}
	})

	t.Run("comment mutation", func(t *testing.T) {
		_, srv := newFakeServer(t, responseSpec{body: commentsNone})
		adapter := newTimeoutAdapter(srv, 2)

		if err := adapter.Comment(context.Background(), testRef, "handoff for run-1", "run-1"); !errors.Is(err, board.ErrUnconfirmed) {
			t.Fatalf("Comment() error = %v, want ErrUnconfirmed when the comment mutation times out", err)
		}
	})
}

func TestCommentDedupeReadTimeoutIsRetryable(t *testing.T) {
	_, srv := newFakeServer(t)
	adapter := newTimeoutAdapter(srv, 1)

	err := adapter.Comment(context.Background(), testRef, "handoff for run-1", "run-1")
	if err == nil {
		t.Fatal("Comment() error = nil, want an error")
	}
	if errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("Comment() error = %v, want a plain retryable error before any mutation", err)
	}
}

func TestUnauthorizedIsNotUnconfirmed(t *testing.T) {
	_, srv := newFakeServer(t, responseSpec{status: http.StatusUnauthorized, body: `{"message":"Bad credentials"}`})
	adapter := New(Config{Endpoint: srv.URL}, srv.Client())

	_, err := adapter.Read(context.Background(), testRef)
	if err == nil {
		t.Fatal("Read() error = nil, want an error")
	}
	if errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("Read() error = %v, want a definite error for 401", err)
	}
}

// A refused credential is a scoping fact, not a transient failure: the handoff
// turns the sentinel into a sentence naming the Secret and the project.
func TestForbiddenIsAccessDenied(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			_, srv := newFakeServer(t, responseSpec{status: status, body: `{"message":"not visible"}`})
			adapter := New(Config{Endpoint: srv.URL}, srv.Client())

			_, err := adapter.Read(context.Background(), testRef)
			if !errors.Is(err, board.ErrAccessDenied) {
				t.Fatalf("Read() error = %v, want board.ErrAccessDenied", err)
			}
		})
	}
}

func TestRateLimitIsRetryableAndKeepsRetryAfter(t *testing.T) {
	cases := []struct {
		name    string
		spec    responseSpec
		readErr bool
	}{
		{
			name: "429 retry-after",
			spec: responseSpec{status: http.StatusTooManyRequests, body: `{"message":"slow down"}`,
				headers: map[string]string{"Retry-After": "30"}},
		},
		{
			name: "403 exhaustion",
			spec: responseSpec{status: http.StatusForbidden, body: `{"message":"API rate limit exceeded"}`,
				headers: map[string]string{"X-RateLimit-Remaining": "0"}},
		},
		{
			name: "graphql rate limit message",
			spec: responseSpec{status: http.StatusOK, body: `{"errors":[{"message":"API rate limit exceeded for installation"}]}`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, srv := newFakeServer(t, tc.spec)
			adapter := New(Config{Endpoint: srv.URL}, srv.Client())
			_, err := adapter.Read(context.Background(), testRef)
			if err == nil {
				t.Fatal("Read() error = nil, want a rate limit error")
			}
			if errors.Is(err, board.ErrAccessDenied) {
				t.Fatalf("Read() error = %v, want rate limit, not access denied", err)
			}
			var limited *board.RateLimitError
			if !errors.As(err, &limited) {
				t.Fatalf("Read() error = %v, want *board.RateLimitError", err)
			}
			if tc.name == "429 retry-after" && limited.RetryAfter != 30*time.Second {
				t.Fatalf("RetryAfter = %s, want 30s", limited.RetryAfter)
			}
		})
	}
}
