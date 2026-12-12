package github

import (
	"context"
	"strings"
	"testing"
)

const (
	viewsPageOne = `{"data":{"viewer":{"projectV2":{"id":"PVT_1","title":"Test","views":{"nodes":[{"id":"PVTV_1","name":"View 1","number":1},{"id":"PVTV_3","name":"View 3","number":3}],"pageInfo":{"hasNextPage":true,"endCursor":"cursor-2"}}}}}}`

	viewsPageTwo = `{"data":{"viewer":{"projectV2":{"id":"PVT_1","title":"Test","views":{"nodes":[{"id":"PVTV_5","name":"AgentArch status view","number":5}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}}`

	viewsNoMatch = `{"data":{"viewer":{"projectV2":{"id":"PVT_1","title":"Test","views":{"nodes":[{"id":"PVTV_1","name":"View 1","number":1}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}}`

	viewsProjectMissing = `{"data":{"viewer":{"projectV2":null}}}`

	createViewOK = `{"data":{"createProjectV2View":{"projectV2View":{"id":"PVTV_9","number":9}}}}`

	updateViewOK = `{"data":{"updateProjectV2View":{"projectV2View":{"id":"PVTV_9"}}}}`
)

// The query documents are duplicated here on purpose: the tests assert the
// helper sends exactly this text, so a change to the constants cannot silently
// change the fixtures too.
const (
	wantProjectViewsQuery = `query ProjectViews($number: Int!, $cursor: String) {
  viewer {
    projectV2(number: $number) {
      id
      title
      views(first: 100, after: $cursor) {
        nodes {
          id
          name
          number
        }
        pageInfo {
          hasNextPage
          endCursor
        }
      }
    }
  }
}`

	wantCreateViewMutation = `mutation CreateView($input: CreateProjectV2ViewInput!) {
  createProjectV2View(input: $input) {
    projectV2View {
      id
      number
    }
  }
}`

	wantUpdateViewMutation = `mutation UpdateView($input: UpdateProjectV2ViewInput!) {
  updateProjectV2View(input: $input) {
    projectV2View {
      id
    }
  }
}`
)

func viewsVariablesFor(number int, cursor string) map[string]any {
	variables := map[string]any{"number": float64(number)}
	if cursor != "" {
		variables["cursor"] = cursor
	}
	return variables
}

func createViewVariablesFor(projectID, name string, layout ViewLayout) map[string]any {
	return map[string]any{"input": map[string]any{
		"projectId": projectID,
		"name":      name,
		"layout":    string(layout),
	}}
}

func updateViewVariablesFor(viewID, name string, layout ViewLayout, filter string) map[string]any {
	return map[string]any{"input": map[string]any{
		"viewId": viewID,
		"name":   name,
		"layout": string(layout),
		"filter": filter,
	}}
}

func TestAdapterUpsertViewCreatesMissingView(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: viewsNoMatch},
		responseSpec{body: createViewOK},
	)
	adapter := newAdapter(t, fake, srv)

	view, err := adapter.UpsertView(context.Background(), ViewSpec{
		ProjectNumber: 1,
		Name:          "AgentArch status view",
		Layout:        ViewLayoutBoard,
	})
	if err != nil {
		t.Fatalf("UpsertView() unexpected error: %v", err)
	}
	if view.ID != "PVTV_9" || view.Number != 9 || !view.Created {
		t.Fatalf("UpsertView() = %+v, want created PVTV_9 (#9)", view)
	}

	requests := fake.captured()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want lookup and create", len(requests))
	}
	requireCall(t, requests[0], wantProjectViewsQuery, viewsVariablesFor(1, ""))
	requireCall(t, requests[1], wantCreateViewMutation,
		createViewVariablesFor("PVT_1", "AgentArch status view", ViewLayoutBoard))
}

func TestAdapterUpsertViewAddsAFilterAfterCreate(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: viewsNoMatch},
		responseSpec{body: createViewOK},
		responseSpec{body: updateViewOK},
	)
	adapter := newAdapter(t, fake, srv)

	view, err := adapter.UpsertView(context.Background(), ViewSpec{
		ProjectNumber: 1,
		Name:          "AgentArch status view",
		Layout:        ViewLayoutBoard,
		Filter:        "label:demo",
	})
	if err != nil {
		t.Fatalf("UpsertView() unexpected error: %v", err)
	}
	if !view.Created {
		t.Fatal("UpsertView() Created = false, want true")
	}

	requests := fake.captured()
	if len(requests) != 3 {
		t.Fatalf("requests = %d, want lookup, create, and filter update", len(requests))
	}
	requireCall(t, requests[2], wantUpdateViewMutation,
		updateViewVariablesFor("PVTV_9", "AgentArch status view", ViewLayoutBoard, "label:demo"))
}

func TestAdapterUpsertViewUpdatesViewByName(t *testing.T) {
	fake, srv := newFakeServer(t,
		responseSpec{body: viewsPageOne},
		responseSpec{body: viewsPageTwo},
		responseSpec{body: updateViewOK},
	)
	adapter := newAdapter(t, fake, srv)

	view, err := adapter.UpsertView(context.Background(), ViewSpec{
		ProjectNumber: 1,
		Name:          "AgentArch status view",
		Layout:        ViewLayoutTable,
		Filter:        "label:demo",
	})
	if err != nil {
		t.Fatalf("UpsertView() unexpected error: %v", err)
	}
	if view.ID != "PVTV_5" || view.Number != 5 || view.Created {
		t.Fatalf("UpsertView() = %+v, want updated PVTV_5 (#5)", view)
	}

	requests := fake.captured()
	if len(requests) != 3 {
		t.Fatalf("requests = %d, want two lookups and one update (no create)", len(requests))
	}
	requireCall(t, requests[0], wantProjectViewsQuery, viewsVariablesFor(1, ""))
	requireCall(t, requests[1], wantProjectViewsQuery, viewsVariablesFor(1, "cursor-2"))
	requireCall(t, requests[2], wantUpdateViewMutation,
		updateViewVariablesFor("PVTV_5", "AgentArch status view", ViewLayoutTable, "label:demo"))
}

func TestAdapterUpsertViewReportsUnknownProject(t *testing.T) {
	fake, srv := newFakeServer(t, responseSpec{body: viewsProjectMissing})
	adapter := newAdapter(t, fake, srv)

	_, err := adapter.UpsertView(context.Background(), ViewSpec{
		ProjectNumber: 1,
		Name:          "AgentArch status view",
		Layout:        ViewLayoutBoard,
	})
	if err == nil || !strings.Contains(err.Error(), "project #1 was not found") {
		t.Fatalf("UpsertView() error = %v, want the missing project named", err)
	}
	if len(fake.captured()) != 1 {
		t.Fatalf("requests = %d, want only the lookup", len(fake.captured()))
	}
}

func TestAdapterUpsertViewReportsGraphQLError(t *testing.T) {
	fake, srv := newFakeServer(t, responseSpec{body: graphqlError})
	adapter := newAdapter(t, fake, srv)

	_, err := adapter.UpsertView(context.Background(), ViewSpec{
		ProjectNumber: 1,
		Name:          "AgentArch status view",
		Layout:        ViewLayoutBoard,
	})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("UpsertView() error = %v, want the GraphQL message", err)
	}
}

func TestPlanViewSendsNothing(t *testing.T) {
	fake, srv := newFakeServer(t)
	newAdapter(t, fake, srv)

	plan, err := PlanView(ViewSpec{
		ProjectNumber: 1,
		Name:          "AgentArch status view",
		Layout:        ViewLayoutBoard,
		Filter:        "label:demo",
	})
	if err != nil {
		t.Fatalf("PlanView() unexpected error: %v", err)
	}
	for name, document := range map[string]string{
		"lookup": plan.Lookup,
		"create": plan.Create,
		"update": plan.Update,
	} {
		if document == "" {
			t.Fatalf("PlanView() %s document is empty", name)
		}
	}
	if got := fake.captured(); len(got) != 0 {
		t.Fatalf("requests = %d, want none during a dry run", len(got))
	}
	if plan.Lookup != wantProjectViewsQuery ||
		plan.Create != wantCreateViewMutation ||
		plan.Update != wantUpdateViewMutation {
		t.Fatal("PlanView() returned an operation other than the one it sends")
	}
}

func TestPlanViewValidatesTheSpec(t *testing.T) {
	valid := ViewSpec{ProjectNumber: 1, Name: "View", Layout: ViewLayoutBoard}
	for _, test := range []struct {
		name string
		spec ViewSpec
	}{
		{name: "no project", spec: ViewSpec{Name: "View", Layout: ViewLayoutBoard}},
		{name: "no name", spec: ViewSpec{ProjectNumber: 1, Layout: ViewLayoutBoard}},
		{name: "no layout", spec: ViewSpec{ProjectNumber: 1, Name: "View"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := PlanView(test.spec); err == nil {
				t.Fatalf("PlanView(%+v) error = nil, want a validation error", test.spec)
			}
		})
	}
	if _, err := PlanView(valid); err != nil {
		t.Fatalf("PlanView(valid) unexpected error: %v", err)
	}
}

func TestParseViewLayout(t *testing.T) {
	for raw, want := range map[string]ViewLayout{
		"board":   ViewLayoutBoard,
		"TABLE":   ViewLayoutTable,
		"roadmap": ViewLayoutRoadmap,
	} {
		got, err := ParseViewLayout(raw)
		if err != nil {
			t.Fatalf("ParseViewLayout(%q) unexpected error: %v", raw, err)
		}
		if got != want {
			t.Fatalf("ParseViewLayout(%q) = %q, want %q", raw, got, want)
		}
	}
	if _, err := ParseViewLayout("timeline"); err == nil {
		t.Fatal("ParseViewLayout(timeline) error = nil, want a rejection")
	}
}
