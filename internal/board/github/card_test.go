package github

import (
	"context"
	"testing"

	"github.com/agentarchdev/agentarch/internal/board"
)

const intakeProjectOK = `{"data":{"viewer":{"projectV2":{"id":"PVT_1","field":{"id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo"},{"id":"opt_done","name":"Done"}]}}},"repository":{"id":"R_1"}}}`

func TestEnsureIssueCardCreatesConfirmsAndMovesNewIssue(t *testing.T) {
	itemEmpty := `{"data":{"item":{"id":"PVTI_new","project":{"id":"PVT_1","number":7,"field":{"id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo"}]}},"fieldValueByName":null,"content":{"__typename":"Issue","comments":{"totalCount":0}}}}}`
	itemTodo := `{"data":{"item":{"id":"PVTI_new","project":{"id":"PVT_1","number":7,"field":{"id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo"}]}},"fieldValueByName":{"name":"Todo","optionId":"opt_todo"},"content":{"__typename":"Issue","comments":{"totalCount":0}}}}}`
	issueWithMarker := `{"data":{"node":{"id":"I_new","number":55,"url":"https://example.invalid/o/r/issues/55","body":"Caller body.\n\nIntake-Key: abc"}}}`
	fake, srv := newFakeServer(t,
		responseSpec{body: intakeProjectOK},
		responseSpec{body: searchEmpty},
		responseSpec{body: createIssueOK},
		responseSpec{body: issueWithMarker},
		responseSpec{body: addItemOK},
		responseSpec{body: `{"data":{"item":{"id":"PVTI_child","project":{"id":"PVT_1","number":7},"content":{"id":"I_child"}}}}`},
		responseSpec{body: itemEmpty},
		responseSpec{body: itemEmpty},
		responseSpec{body: updateFieldOK},
		responseSpec{body: itemTodo},
	)
	adapter := newAdapter(t, fake, srv)
	created, err := adapter.EnsureIssueCard(context.Background(), board.CardDraft{
		Board: "7", Repository: "octo/repo", Column: "Todo",
		Title: "Fix it", Body: "Caller body.", Marker: "Intake-Key: abc",
	})
	if err != nil {
		t.Fatalf("EnsureIssueCard: %v", err)
	}
	if !created.Created || created.Column != "Todo" || created.Ref.Item != "PVTI_child" ||
		created.Issue.ID != "I_child" || created.Issue.Number != 13 {
		t.Fatalf("created = %+v, want confirmed Todo card", created)
	}
	requests := fake.captured()
	if len(requests) != 10 {
		t.Fatalf("requests = %d, want 10: %+v", len(requests), requests)
	}
	requireCall(t, requests[0], intakeProjectQuery, map[string]any{"number": float64(7), "owner": "octo", "name": "repo"})
	requireCall(t, requests[1], searchIssuesQuery, map[string]any{"q": `repo:octo/repo in:body "Intake-Key: abc"`})
	requireCall(t, requests[2], createIssueMutation, map[string]any{
		"input": map[string]any{"repositoryId": "R_1", "title": "Fix it", "body": "Caller body.\n\nIntake-Key: abc"},
	})
}

func TestEnsureIssueCardReusesMarkerCardWithoutCreating(t *testing.T) {
	searchFound := `{"data":{"search":{"nodes":[{"id":"I_1","number":12,"url":"https://example.invalid/o/r/issues/12","title":"Already here","body":"Body.\n\nIntake-Key: abc","projectItems":{"nodes":[{"id":"PVTI_1","project":{"number":7}}]}}]}}}`
	itemTodo := `{"data":{"item":{"id":"PVTI_1","project":{"id":"PVT_1","number":7,"field":{"id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo"}]}},"fieldValueByName":{"name":"Todo","optionId":"opt_todo"},"content":{"__typename":"Issue","comments":{"totalCount":0}}}}}`
	fake, srv := newFakeServer(t,
		responseSpec{body: intakeProjectOK},
		responseSpec{body: searchFound},
		responseSpec{body: itemTodo},
	)
	adapter := newAdapter(t, fake, srv)
	created, err := adapter.EnsureIssueCard(context.Background(), board.CardDraft{
		Board: "7", Repository: "octo/repo", Column: "Todo",
		Title: "Different", Body: "Different", Marker: "Intake-Key: abc",
	})
	if err != nil {
		t.Fatalf("EnsureIssueCard: %v", err)
	}
	if created.Created || created.Ref.Item != "PVTI_1" || created.Column != "Todo" || created.Issue.Number != 12 {
		t.Fatalf("created = %+v, want existing card reused", created)
	}
	if len(fake.captured()) != 3 {
		t.Fatalf("requests = %d, want project+search+read without create/add/move", len(fake.captured()))
	}
}

func TestEnsureIssueCardAdoptsExistingIssueOnlyWhenUnset(t *testing.T) {
	issueOffBoard := `{"data":{"node":{"id":"I_9","number":9,"url":"https://example.invalid/octo/repo/issues/9","body":"Do it","repository":{"nameWithOwner":"octo/repo"},"projectItems":{"nodes":[]}}}}`
	itemEmpty := `{"data":{"item":{"id":"PVTI_9","project":{"id":"PVT_1","number":7,"field":{"id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo"}]}},"fieldValueByName":null,"content":{"__typename":"Issue","comments":{"totalCount":0}}}}}`
	itemTodo := `{"data":{"item":{"id":"PVTI_9","project":{"id":"PVT_1","number":7,"field":{"id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo"}]}},"fieldValueByName":{"name":"Todo","optionId":"opt_todo"},"content":{"__typename":"Issue","comments":{"totalCount":0}}}}}`
	fake, srv := newFakeServer(t,
		responseSpec{body: intakeProjectOK},
		responseSpec{body: issueOffBoard},
		responseSpec{body: `{"data":{"addProjectV2ItemById":{"item":{"id":"PVTI_9"}}}}`},
		responseSpec{body: `{"data":{"item":{"id":"PVTI_9","project":{"id":"PVT_1","number":7},"content":{"id":"I_9"}}}}`},
		responseSpec{body: itemEmpty},
		responseSpec{body: itemEmpty},
		responseSpec{body: updateFieldOK},
		responseSpec{body: itemTodo},
	)
	adapter := newAdapter(t, fake, srv)
	created, err := adapter.EnsureIssueCard(context.Background(), board.CardDraft{
		Board: "7", Repository: "octo/repo", Column: "Todo", Title: "Ignored",
		ExistingIssue: &board.IssueRef{ID: "I_9", Number: 9, URL: "https://example.invalid/octo/repo/issues/9"},
	})
	if err != nil {
		t.Fatalf("EnsureIssueCard: %v", err)
	}
	if !created.Created || created.Column != "Todo" || created.Ref.Item != "PVTI_9" {
		t.Fatalf("created = %+v, want adopted issue moved to Todo", created)
	}
	if len(fake.captured()) != 8 {
		t.Fatalf("requests = %d, want 8", len(fake.captured()))
	}
}
