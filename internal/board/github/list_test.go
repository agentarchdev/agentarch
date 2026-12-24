package github

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
)

func TestListItemsFiltersColumnsAndExtractsPriority(t *testing.T) {
	body := `{"data":{"repository":{"owner":{"projectV2":{"id":"PVT_1","items":{"nodes":[
		{"id":"PVTI_1","updatedAt":"2026-04-01T10:00:00Z","status":{"name":"Todo"},"priority":{"name":"P1"},"content":{"__typename":"Issue","id":"I_1","title":"First","url":"https://example.invalid/1","createdAt":"2026-03-01T00:00:00Z","repository":{"nameWithOwner":"o/r"},"labels":{"nodes":[{"name":"priority:P5"}]}}},
		{"id":"PVTI_2","updatedAt":"2026-04-01T10:01:00Z","status":{"name":"Done"},"priority":{"name":"P0"},"content":{"__typename":"Issue","id":"I_2","title":"Skip","repository":{"nameWithOwner":"o/r"}}},
		{"id":"PVTI_3","updatedAt":"2026-04-01T10:02:00Z","status":{"name":"Todo"},"priority":null,"content":{"__typename":"Issue","id":"I_3","title":"Labeled","url":"https://example.invalid/3","createdAt":"2026-03-02T00:00:00Z","repository":{"nameWithOwner":"o/r"},"labels":{"nodes":[{"name":"bug"},{"name":"priority:P2"}]}}},
		{"id":"PVTI_4","updatedAt":"2026-04-01T10:03:00Z","status":{"name":"Todo"},"priority":{"number":7},"content":{"__typename":"PullRequest","id":"PR_1","title":"PR","createdAt":"2026-03-03T00:00:00Z","repository":{"nameWithOwner":"o/r"}}},
		{"id":"PVTI_5","updatedAt":"2026-04-01T10:04:00Z","status":{"name":"Todo"},"priority":{"text":"high"},"content":{"__typename":"ProjectV2DraftIssue","title":"Draft"}}
	],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}}}`
	fake, srv := newFakeServer(t, responseSpec{body: body})
	adapter := New(Config{Endpoint: srv.URL, Token: "t"}, nil)
	items, err := adapter.ListItems(context.Background(), "o/r", "7", []string{"Todo"})
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if len(items) != 4 {
		t.Fatalf("items = %d, want 4 (Done filtered): %+v", len(items), items)
	}
	if len(fake.requests) != 1 || fake.requests[0].gql.Query != projectItemsQuery {
		t.Fatalf("request query mismatch: %+v", fake.requests)
	}
	if items[0].Priority != "P1" || items[1].Priority != "P2" || items[2].Priority != "7" || items[3].Priority != "high" {
		t.Fatalf("priorities = %q %q %q %q", items[0].Priority, items[1].Priority, items[2].Priority, items[3].Priority)
	}
	if items[0].ContentID != "I_1" || items[0].Repository != "o/r" || !items[0].CreatedAt.Equal(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("item[0] = %+v", items[0])
	}
	if !items[3].Draft {
		t.Fatal("draft item was not marked draft")
	}
}

func TestListItemsPaginatesAndRejectsMissingProject(t *testing.T) {
	page1 := `{"data":{"repository":{"owner":{"projectV2":{"id":"PVT_1","items":{"nodes":[{"id":"PVTI_1","updatedAt":"2026-04-01T10:00:00Z","status":{"name":"Todo"},"content":{"__typename":"Issue","id":"I_1","repository":{"nameWithOwner":"o/r"}}}],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}}}}}}}`
	page2 := `{"data":{"repository":{"owner":{"projectV2":{"id":"PVT_1","items":{"nodes":[{"id":"PVTI_2","updatedAt":"2026-04-01T10:01:00Z","status":{"name":"Todo"},"content":{"__typename":"Issue","id":"I_2","repository":{"nameWithOwner":"o/r"}}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}}}`
	fake, srv := newFakeServer(t, responseSpec{body: page1}, responseSpec{body: page2})
	items, err := New(Config{Endpoint: srv.URL}, nil).ListItems(context.Background(), "o/r", "7", []string{"Todo"})
	if err != nil || len(items) != 2 || len(fake.requests) != 2 {
		t.Fatalf("ListItems = %d, %v; requests=%d", len(items), err, len(fake.requests))
	}
	_, srvMissing := newFakeServer(t, responseSpec{body: `{"data":{"repository":{"owner":{"projectV2":null}}}}`})
	_, err = New(Config{Endpoint: srvMissing.URL}, nil).ListItems(context.Background(), "o/r", "7", []string{"Todo"})
	if !errors.Is(err, board.ErrItemAbsent) {
		t.Fatalf("missing project error = %v, want ErrItemAbsent", err)
	}
}
