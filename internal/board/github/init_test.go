package github

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/board"
)

const (
	initOwnerUser = `{"data":{"user":{"id":"U_1","login":"bolacha"}}}`
	initOwnerOrg  = `{"data":{"organization":{"id":"O_1","login":"agentarchdev"}}}`

	initOwnerUserMissing = `{"data":{"user":null}}`
	initOwnerOrgMissing  = `{"data":{"organization":null}}`

	initProjectsNone = `{"data":{"user":{"projectsV2":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`
	initProjectsOrg  = `{"data":{"organization":{"projectsV2":{"nodes":[{"id":"PVT_7","number":7,"title":"AgentArch board"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`

	initProjectByNumberOrg  = `{"data":{"organization":{"projectV2":{"id":"PVT_7","number":7,"title":"AgentArch board"}}}}`
	initProjectByNumberUser = `{"data":{"user":{"projectV2":{"id":"PVT_7","number":7,"title":"AgentArch board"}}}}`
	initProjectMissingOrg   = `{"data":{"organization":{"projectV2":null}}}`

	initCreateProjectOK = `{"data":{"createProjectV2":{"projectV2":{"id":"PVT_9","number":9,"title":"AgentArch board"}}}}`

	initFieldsNone       = `{"data":{"node":{"id":"PVT_9","fields":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`
	initFieldsExisting   = `{"data":{"node":{"id":"PVT_7","fields":{"nodes":[{"__typename":"ProjectV2SingleSelectField","id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo","color":"BLUE","description":"queued"},{"id":"opt_done","name":"Done","color":"GREEN","description":""}]}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`
	initFieldsComplete   = `{"data":{"node":{"id":"PVT_7","fields":{"nodes":[{"__typename":"ProjectV2SingleSelectField","id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo","color":"BLUE","description":""},{"id":"opt_verify","name":"Verify","color":"GREEN","description":""},{"id":"opt_review","name":"Review","color":"YELLOW","description":""},{"id":"opt_blocked","name":"Blocked","color":"ORANGE","description":""}]}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`
	initFieldsTextStatus = `{"data":{"node":{"id":"PVT_7","fields":{"nodes":[{"__typename":"ProjectV2Field","name":"Status"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`

	initCreateFieldOK = `{"data":{"createProjectV2Field":{"projectV2Field":{"id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo","color":"GRAY","description":""},{"id":"opt_verify","name":"Verify","color":"BLUE","description":""},{"id":"opt_review","name":"Review","color":"GREEN","description":""},{"id":"opt_blocked","name":"Blocked","color":"YELLOW","description":""}]}}}}`

	initUpdateFieldOK = `{"data":{"updateProjectV2Field":{"projectV2Field":{"id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo","color":"BLUE","description":"queued"},{"id":"opt_done","name":"Done","color":"GREEN","description":""},{"id":"opt_verify","name":"Verify","color":"BLUE","description":""},{"id":"opt_review","name":"Review","color":"GREEN","description":""},{"id":"opt_blocked","name":"Blocked","color":"YELLOW","description":""}]}}}}`

	initViewsNone          = `{"data":{"node":{"id":"PVT_9","views":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`
	initViewsExistingBoard = `{"data":{"node":{"id":"PVT_7","views":{"nodes":[{"id":"PVTV_1","name":"Board","number":1,"layout":"BOARD_LAYOUT","filter":"label:demo"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`
	initViewsExistingTable = `{"data":{"node":{"id":"PVT_7","views":{"nodes":[{"id":"PVTV_2","name":"Board","number":2,"layout":"TABLE_LAYOUT","filter":"label:demo"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`
	initPermissionError    = `{"errors":[{"message":"Resource not accessible by personal access token"}]}`
	initNoViewAfterCreate  = `{"data":{"createProjectV2View":{"projectV2View":{"id":"PVTV_9","number":9}}}}`
)

func TestEnsureBoardCreatesProjectFieldAndViewForUser(t *testing.T) {
	spec := InitSpec{
		Owner:      "bolacha",
		OwnerType:  OwnerTypeUser,
		Title:      "AgentArch board",
		Columns:    []string{"Todo", "Verify", "Review", "Blocked"},
		ViewName:   "Board",
		ViewLayout: ViewLayoutBoard,
	}
	fake, srv := newFakeServer(t,
		responseSpec{body: initOwnerUser},
		responseSpec{body: initProjectsNone},
		responseSpec{body: initCreateProjectOK},
		responseSpec{body: initFieldsNone},
		responseSpec{body: initCreateFieldOK},
		responseSpec{body: initViewsNone},
		responseSpec{body: initNoViewAfterCreate},
	)
	adapter := newAdapter(t, fake, srv)

	result, err := adapter.EnsureBoard(context.Background(), spec)
	if err != nil {
		t.Fatalf("EnsureBoard() unexpected error: %v", err)
	}
	if result.ProjectID != "PVT_9" || result.ProjectNumber != 9 || !result.ProjectCreated {
		t.Fatalf("result = %+v, want created project #9", result)
	}
	if !result.StatusFieldCreated || result.StatusFieldID != "F_status" {
		t.Fatalf("result = %+v, want created Status field", result)
	}
	if !reflect.DeepEqual(result.StatusOptions, []string{"Todo", "Verify", "Review", "Blocked"}) {
		t.Fatalf("StatusOptions = %v", result.StatusOptions)
	}
	if !result.ViewCreated || result.ViewID != "PVTV_9" || result.ViewNumber != 9 {
		t.Fatalf("result = %+v, want created view #9", result)
	}

	requests := fake.captured()
	if len(requests) != 7 {
		t.Fatalf("requests = %d, want owner, project lookup, create, field lookup, field create, view lookup, view create", len(requests))
	}
	requireQuery(t, requests[0], userOwnerQuery)
	requireQuery(t, requests[1], userProjectsByTitleQuery)
	requireCall(t, requests[2], createProjectMutation, map[string]any{"input": map[string]any{
		"ownerId": "U_1", "title": "AgentArch board",
	}})
	requireQuery(t, requests[3], projectFieldsQuery)
	requireCall(t, requests[4], createStatusFieldMutation, map[string]any{"input": map[string]any{
		"projectId": "PVT_9",
		"dataType":  "SINGLE_SELECT",
		"name":      "Status",
		"singleSelectOptions": []any{
			map[string]any{"name": "Todo", "color": "GRAY", "description": ""},
			map[string]any{"name": "Verify", "color": "BLUE", "description": ""},
			map[string]any{"name": "Review", "color": "GREEN", "description": ""},
			map[string]any{"name": "Blocked", "color": "YELLOW", "description": ""},
		},
	}})
	requireQuery(t, requests[5], projectViewsForInitQuery)
	requireCall(t, requests[6], createViewMutation, map[string]any{"input": map[string]any{
		"projectId": "PVT_9", "name": "Board", "layout": "BOARD_LAYOUT",
	}})
}

func TestEnsureBoardFindsOrgProjectAndAppendsMissingOptions(t *testing.T) {
	spec := InitSpec{
		Owner:         "agentarchdev",
		OwnerType:     OwnerTypeOrg,
		ProjectNumber: 7,
		Columns:       []string{"Todo", "Verify", "Review", "Blocked"},
		ViewName:      "Board",
		ViewLayout:    ViewLayoutBoard,
	}
	fake, srv := newFakeServer(t,
		responseSpec{body: initOwnerOrg},
		responseSpec{body: initProjectByNumberOrg},
		responseSpec{body: initFieldsExisting},
		responseSpec{body: initUpdateFieldOK},
		responseSpec{body: initViewsExistingBoard},
	)
	adapter := newAdapter(t, fake, srv)

	result, err := adapter.EnsureBoard(context.Background(), spec)
	if err != nil {
		t.Fatalf("EnsureBoard() unexpected error: %v", err)
	}
	if result.ProjectCreated || result.ProjectID != "PVT_7" || result.ProjectNumber != 7 {
		t.Fatalf("result = %+v, want existing org project #7", result)
	}
	if result.StatusFieldCreated {
		t.Fatal("StatusFieldCreated = true, want false")
	}
	if !reflect.DeepEqual(result.ExistingOptions, []string{"Todo", "Done"}) {
		t.Fatalf("ExistingOptions = %v, want Todo and Done preserved", result.ExistingOptions)
	}
	if !reflect.DeepEqual(result.AddedOptions, []string{"Verify", "Review", "Blocked"}) {
		t.Fatalf("AddedOptions = %v, want only missing options", result.AddedOptions)
	}
	if !reflect.DeepEqual(result.StatusOptions, []string{"Todo", "Done", "Verify", "Review", "Blocked"}) {
		t.Fatalf("StatusOptions = %v, want existing order plus appended missing", result.StatusOptions)
	}
	if result.ViewCreated || result.ViewUpdated {
		t.Fatalf("result = %+v, want existing board view left unchanged", result)
	}

	requests := fake.captured()
	if len(requests) != 5 {
		t.Fatalf("requests = %d, want owner, project, fields, update, views", len(requests))
	}
	requireQuery(t, requests[0], orgOwnerQuery)
	requireCall(t, requests[1], orgProjectByNumberQuery, map[string]any{
		"login": "agentarchdev", "number": float64(7),
	})
	requireQuery(t, requests[2], projectFieldsQuery)
	requireCall(t, requests[3], updateStatusFieldMutation, map[string]any{"input": map[string]any{
		"fieldId": "F_status",
		"singleSelectOptions": []any{
			map[string]any{"id": "opt_todo", "name": "Todo", "color": "BLUE", "description": "queued"},
			map[string]any{"id": "opt_done", "name": "Done", "color": "GREEN", "description": ""},
			map[string]any{"name": "Verify", "color": "BLUE", "description": ""},
			map[string]any{"name": "Review", "color": "GREEN", "description": ""},
			map[string]any{"name": "Blocked", "color": "YELLOW", "description": ""},
		},
	}})
	requireQuery(t, requests[4], projectViewsForInitQuery)
}

func TestEnsureBoardIsIdempotentWhenAlreadyProvisioned(t *testing.T) {
	spec := InitSpec{
		Owner:         "agentarchdev",
		OwnerType:     OwnerTypeOrg,
		ProjectNumber: 7,
		Columns:       []string{"Todo", "Verify", "Review", "Blocked"},
		ViewName:      "Board",
		ViewLayout:    ViewLayoutBoard,
	}
	fake, srv := newFakeServer(t,
		responseSpec{body: initOwnerOrg},
		responseSpec{body: initProjectByNumberOrg},
		responseSpec{body: initFieldsComplete},
		responseSpec{body: initViewsExistingBoard},
	)
	adapter := newAdapter(t, fake, srv)

	result, err := adapter.EnsureBoard(context.Background(), spec)
	if err != nil {
		t.Fatalf("EnsureBoard() unexpected error: %v", err)
	}
	if result.ProjectCreated || result.StatusFieldCreated || len(result.AddedOptions) != 0 ||
		result.ViewCreated || result.ViewUpdated {
		t.Fatalf("result = %+v, want no changes on an already provisioned board", result)
	}
	requests := fake.captured()
	if len(requests) != 4 {
		t.Fatalf("requests = %d, want only reads (owner, project, fields, views)", len(requests))
	}
	for _, request := range requests {
		if strings.Contains(request.gql.Query, "mutation") {
			t.Fatalf("idempotent run sent a mutation: %s", request.gql.Query)
		}
	}
}

func TestEnsureBoardUpdatesViewLayoutPreservingFilter(t *testing.T) {
	spec := InitSpec{
		Owner:         "agentarchdev",
		OwnerType:     OwnerTypeOrg,
		ProjectNumber: 7,
		Columns:       []string{"Todo", "Verify", "Review", "Blocked"},
		ViewName:      "Board",
		ViewLayout:    ViewLayoutBoard,
	}
	fake, srv := newFakeServer(t,
		responseSpec{body: initOwnerOrg},
		responseSpec{body: initProjectByNumberOrg},
		responseSpec{body: initFieldsComplete},
		responseSpec{body: initViewsExistingTable},
		responseSpec{body: updateViewOK},
	)
	adapter := newAdapter(t, fake, srv)

	result, err := adapter.EnsureBoard(context.Background(), spec)
	if err != nil {
		t.Fatalf("EnsureBoard() unexpected error: %v", err)
	}
	if !result.ViewUpdated || result.ViewCreated {
		t.Fatalf("result = %+v, want updated existing view", result)
	}
	requireCall(t, fake.captured()[4], updateViewMutation, map[string]any{"input": map[string]any{
		"viewId": "PVTV_2", "name": "Board", "layout": "BOARD_LAYOUT", "filter": "label:demo",
	}})
}

func TestEnsureBoardReportsOwnerTypeAndLookupErrors(t *testing.T) {
	t.Run("org passed as user", func(t *testing.T) {
		fake, srv := newFakeServer(t,
			responseSpec{body: initOwnerUserMissing},
			responseSpec{body: initOwnerOrg},
		)
		adapter := newAdapter(t, fake, srv)
		_, err := adapter.EnsureBoard(context.Background(), InitSpec{
			Owner: "agentarchdev", OwnerType: OwnerTypeUser, Title: "Board",
			Columns: []string{"Todo"}, ViewName: "Board", ViewLayout: ViewLayoutBoard,
		})
		if err == nil || !strings.Contains(err.Error(), "is an organization") {
			t.Fatalf("EnsureBoard() error = %v, want wrong owner type named", err)
		}
		if len(fake.captured()) != 2 {
			t.Fatalf("requests = %d, want user lookup then org lookup", len(fake.captured()))
		}
		requireQuery(t, fake.captured()[0], userOwnerQuery)
		requireQuery(t, fake.captured()[1], orgOwnerQuery)
	})
	t.Run("user passed as org", func(t *testing.T) {
		fake, srv := newFakeServer(t,
			responseSpec{body: initOwnerOrgMissing},
			responseSpec{body: initOwnerUser},
		)
		adapter := newAdapter(t, fake, srv)
		_, err := adapter.EnsureBoard(context.Background(), InitSpec{
			Owner: "bolacha", OwnerType: OwnerTypeOrg, Title: "Board",
			Columns: []string{"Todo"}, ViewName: "Board", ViewLayout: ViewLayoutBoard,
		})
		if err == nil || !strings.Contains(err.Error(), "is a user") {
			t.Fatalf("EnsureBoard() error = %v, want wrong owner type named", err)
		}
	})
	t.Run("missing owner", func(t *testing.T) {
		fake, srv := newFakeServer(t,
			responseSpec{body: initOwnerUserMissing},
			responseSpec{body: initOwnerOrgMissing},
		)
		adapter := newAdapter(t, fake, srv)
		_, err := adapter.EnsureBoard(context.Background(), InitSpec{
			Owner: "nobody", OwnerType: OwnerTypeUser, Title: "Board",
			Columns: []string{"Todo"}, ViewName: "Board", ViewLayout: ViewLayoutBoard,
		})
		if err == nil || !strings.Contains(err.Error(), `user "nobody" was not found`) {
			t.Fatalf("EnsureBoard() error = %v, want owner not found", err)
		}
	})
	t.Run("project number missing", func(t *testing.T) {
		fake, srv := newFakeServer(t,
			responseSpec{body: initOwnerOrg},
			responseSpec{body: initProjectMissingOrg},
		)
		adapter := newAdapter(t, fake, srv)
		_, err := adapter.EnsureBoard(context.Background(), InitSpec{
			Owner: "agentarchdev", OwnerType: OwnerTypeOrg, ProjectNumber: 99,
			Columns: []string{"Todo"}, ViewName: "Board", ViewLayout: ViewLayoutBoard,
		})
		if err == nil || !strings.Contains(err.Error(), "project #99 was not found") {
			t.Fatalf("EnsureBoard() error = %v, want project not found", err)
		}
	})
	t.Run("duplicate project titles", func(t *testing.T) {
		duplicate := `{"data":{"organization":{"projectsV2":{"nodes":[{"id":"PVT_1","number":1,"title":"Board"},{"id":"PVT_2","number":2,"title":"Board"}],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`
		fake, srv := newFakeServer(t,
			responseSpec{body: initOwnerOrg},
			responseSpec{body: duplicate},
		)
		adapter := newAdapter(t, fake, srv)
		_, err := adapter.EnsureBoard(context.Background(), InitSpec{
			Owner: "agentarchdev", OwnerType: OwnerTypeOrg, Title: "Board",
			Columns: []string{"Todo"}, ViewName: "Board", ViewLayout: ViewLayoutBoard,
		})
		if err == nil || !strings.Contains(err.Error(), "pass --project") {
			t.Fatalf("EnsureBoard() error = %v, want duplicate title refusal", err)
		}
	})
	t.Run("status field is not single select", func(t *testing.T) {
		fake, srv := newFakeServer(t,
			responseSpec{body: initOwnerOrg},
			responseSpec{body: initProjectByNumberOrg},
			responseSpec{body: initFieldsTextStatus},
		)
		adapter := newAdapter(t, fake, srv)
		_, err := adapter.EnsureBoard(context.Background(), InitSpec{
			Owner: "agentarchdev", OwnerType: OwnerTypeOrg, ProjectNumber: 7,
			Columns: []string{"Todo"}, ViewName: "Board", ViewLayout: ViewLayoutBoard,
		})
		if err == nil || !strings.Contains(err.Error(), "not a single-select field") {
			t.Fatalf("EnsureBoard() error = %v, want field type refusal", err)
		}
	})
}

func TestEnsureBoardReportsPermissionAndUnconfirmedMutations(t *testing.T) {
	spec := InitSpec{
		Owner: "bolacha", OwnerType: OwnerTypeUser, Title: "AgentArch board",
		Columns: []string{"Todo"}, ViewName: "Board", ViewLayout: ViewLayoutBoard,
	}
	t.Run("graphql permission error is access denied", func(t *testing.T) {
		fake, srv := newFakeServer(t,
			responseSpec{body: initOwnerUser},
			responseSpec{body: initProjectsNone},
			responseSpec{body: initPermissionError},
		)
		adapter := newAdapter(t, fake, srv)
		_, err := adapter.EnsureBoard(context.Background(), spec)
		if !errors.Is(err, board.ErrAccessDenied) {
			t.Fatalf("EnsureBoard() error = %v, want ErrAccessDenied", err)
		}
		if errors.Is(err, board.ErrUnconfirmed) {
			t.Fatalf("EnsureBoard() error = %v, want a definitive refusal, not unconfirmed", err)
		}
	})
	t.Run("mutation timeout is unconfirmed", func(t *testing.T) {
		_, srv := newFakeServer(t,
			responseSpec{body: initOwnerUser},
			responseSpec{body: initProjectsNone},
			responseSpec{body: initCreateProjectOK},
		)
		adapter := newTimeoutAdapter(srv, 3)
		_, err := adapter.EnsureBoard(context.Background(), spec)
		if !errors.Is(err, board.ErrUnconfirmed) {
			t.Fatalf("EnsureBoard() error = %v, want ErrUnconfirmed", err)
		}
	})
	t.Run("mutation gateway timeout is unconfirmed", func(t *testing.T) {
		_, srv := newFakeServer(t,
			responseSpec{body: initOwnerUser},
			responseSpec{body: initProjectsNone},
			responseSpec{status: http.StatusBadGateway, body: "bad gateway"},
		)
		adapter := New(Config{Endpoint: srv.URL}, srv.Client())
		_, err := adapter.EnsureBoard(context.Background(), spec)
		if !errors.Is(err, board.ErrUnconfirmed) {
			t.Fatalf("EnsureBoard() error = %v, want ErrUnconfirmed", err)
		}
	})
}

func TestPlanBoardInitReturnsGraphQLWithoutCallingGitHub(t *testing.T) {
	fake, srv := newFakeServer(t)
	_ = newAdapter(t, fake, srv)
	plan, err := PlanBoardInit(InitSpec{
		Owner: "bolacha", OwnerType: OwnerTypeUser, Title: "AgentArch board",
		Columns:  []string{"Todo", "Verify", "Review", "Blocked"},
		ViewName: "Board", ViewLayout: ViewLayoutBoard,
	})
	if err != nil {
		t.Fatalf("PlanBoardInit() unexpected error: %v", err)
	}
	for name, document := range map[string]string{
		"owner lookup":   plan.OwnerLookup,
		"project lookup": plan.ProjectLookup,
		"project create": plan.ProjectCreate,
		"status lookup":  plan.StatusLookup,
		"status create":  plan.StatusCreate,
		"status update":  plan.StatusUpdate,
		"view lookup":    plan.ViewLookup,
		"view create":    plan.ViewCreate,
		"view update":    plan.ViewUpdate,
	} {
		if strings.TrimSpace(document) == "" {
			t.Fatalf("PlanBoardInit() %s document is empty", name)
		}
	}
	if plan.OwnerLookup != userOwnerQuery || plan.ProjectLookup != userProjectsByTitleQuery {
		t.Fatal("PlanBoardInit() returned owner/project queries that do not match the spec")
	}
	if !strings.Contains(plan.ProjectCreate, "createProjectV2") ||
		!strings.Contains(plan.StatusUpdate, "updateProjectV2Field") ||
		!strings.Contains(plan.ViewCreate, "createProjectV2View") {
		t.Fatal("PlanBoardInit() does not return the expected mutations")
	}
	if len(fake.captured()) != 0 {
		t.Fatalf("requests = %d, want none for a dry-run plan", len(fake.captured()))
	}
}

func TestPlanBoardInitValidatesSpec(t *testing.T) {
	valid := InitSpec{
		Owner: "bolacha", OwnerType: OwnerTypeUser, Title: "Board",
		Columns: []string{"Todo"}, ViewName: "Board", ViewLayout: ViewLayoutBoard,
	}
	for _, test := range []struct {
		name string
		spec InitSpec
	}{
		{name: "no owner", spec: InitSpec{OwnerType: OwnerTypeUser, Title: "B", Columns: []string{"Todo"}}},
		{name: "no owner type", spec: InitSpec{Owner: "bolacha", Title: "B", Columns: []string{"Todo"}}},
		{name: "bad owner type", spec: InitSpec{Owner: "bolacha", OwnerType: "team", Title: "B", Columns: []string{"Todo"}}},
		{name: "no title or number", spec: InitSpec{Owner: "bolacha", OwnerType: OwnerTypeUser, Columns: []string{"Todo"}}},
		{name: "no columns", spec: InitSpec{Owner: "bolacha", OwnerType: OwnerTypeUser, Title: "B"}},
		{name: "duplicate columns", spec: InitSpec{Owner: "bolacha", OwnerType: OwnerTypeUser, Title: "B", Columns: []string{"Todo", "Todo"}}},
		{name: "slash in column", spec: InitSpec{Owner: "bolacha", OwnerType: OwnerTypeUser, Title: "B", Columns: []string{"Review/2"}}},
		{name: "control character in column", spec: InitSpec{Owner: "bolacha", OwnerType: OwnerTypeUser, Title: "B", Columns: []string{"Review\n2"}}},
		{name: "bad layout", spec: InitSpec{Owner: "bolacha", OwnerType: OwnerTypeUser, Title: "B", Columns: []string{"Todo"}, ViewLayout: "timeline"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := PlanBoardInit(test.spec); err == nil {
				t.Fatalf("PlanBoardInit(%+v) error = nil, want validation failure", test.spec)
			}
		})
	}
	if _, err := PlanBoardInit(valid); err != nil {
		t.Fatalf("PlanBoardInit(valid) unexpected error: %v", err)
	}
}

const initCreateFieldWithProgressOK = `{"data":{"createProjectV2Field":{"projectV2Field":{"id":"F_status","name":"Status","options":[{"id":"opt_todo","name":"Todo","color":"GRAY","description":""},{"id":"opt_progress","name":"In Progress","color":"BLUE","description":""}]}}}}`

func TestEnsureBoardAcceptsStatusColumnsWithSpaces(t *testing.T) {
	spec := InitSpec{
		Owner:      "bolacha",
		OwnerType:  OwnerTypeUser,
		Title:      "AgentArch board",
		Columns:    []string{"Todo", "In Progress"},
		ViewName:   "Board",
		ViewLayout: ViewLayoutBoard,
	}
	if _, err := PlanBoardInit(spec); err != nil {
		t.Fatalf("PlanBoardInit() rejected a column with a space: %v", err)
	}
	fake, srv := newFakeServer(t,
		responseSpec{body: initOwnerUser},
		responseSpec{body: initProjectsNone},
		responseSpec{body: initCreateProjectOK},
		responseSpec{body: initFieldsNone},
		responseSpec{body: initCreateFieldWithProgressOK},
		responseSpec{body: initViewsNone},
		responseSpec{body: initNoViewAfterCreate},
	)
	adapter := newAdapter(t, fake, srv)
	result, err := adapter.EnsureBoard(context.Background(), spec)
	if err != nil {
		t.Fatalf("EnsureBoard() rejected a column with a space: %v", err)
	}
	if !reflect.DeepEqual(result.StatusOptions, []string{"Todo", "In Progress"}) {
		t.Fatalf("StatusOptions = %v, want Todo and In Progress", result.StatusOptions)
	}
	requests := fake.captured()
	if len(requests) != 7 {
		t.Fatalf("requests = %d, want the full create sequence", len(requests))
	}
	requireCall(t, requests[4], createStatusFieldMutation, map[string]any{"input": map[string]any{
		"projectId": "PVT_9",
		"dataType":  "SINGLE_SELECT",
		"name":      "Status",
		"singleSelectOptions": []any{
			map[string]any{"name": "Todo", "color": "GRAY", "description": ""},
			map[string]any{"name": "In Progress", "color": "BLUE", "description": ""},
		},
	}})
}

func requireQuery(t *testing.T, got capturedRequest, want string) {
	t.Helper()
	if got.gql.Query != want {
		t.Fatalf("query =\n%s\nwant\n%s", got.gql.Query, want)
	}
}
