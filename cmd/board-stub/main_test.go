package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestHandler(t *testing.T) (http.Handler, *state) {
	t.Helper()
	st := newState(7, "")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return newHandler(logger, st), st
}

// graphql posts one operation, the way the adapter does.
func graphql(t *testing.T, handler http.Handler, query string, variables string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"query":` + strconvQuote(query) + `,"variables":` + variables + `}`
	req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func strconvQuote(s string) string {
	encoded, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func card(t *testing.T, st *state) map[string]any {
	t.Helper()
	snapshot := st.snapshot()
	return snapshot
}

func moveVars(optionID string) string {
	return `{"input":{"projectId":"PROJ_stub","itemId":"PVTI_stub","fieldId":"FIELD_status",` +
		`"value":{"singleSelectOptionId":"` + optionID + `"}}}`
}

const moveQuery = `mutation UpdateField($input: UpdateProjectV2ItemFieldValueInput!) {` +
	` updateProjectV2ItemFieldValue(input: $input) { projectV2Item { id } } }`

const commentQuery = `mutation AddComment($input: AddCommentInput!) {` +
	` addComment(input: $input) { commentEdge { node { id } } } }`

func TestMoveWritesTheColumn(t *testing.T) {
	handler, st := newTestHandler(t)

	rec := graphql(t, handler, moveQuery, moveVars("OPT_review"))
	if rec.Code != http.StatusOK {
		t.Fatalf("move HTTP = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := card(t, st)["column"]; got != "Review" {
		t.Fatalf("column = %v, want Review", got)
	}
}

func TestMoveRejectsAnUnknownOption(t *testing.T) {
	handler, st := newTestHandler(t)

	rec := graphql(t, handler, moveQuery, moveVars("OPT_missing"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("move HTTP = %d, want 422", rec.Code)
	}
	if got := card(t, st)["column"]; got != "Todo" {
		t.Fatalf("column = %v, want Todo unchanged", got)
	}
}

func TestCommentAppendsOnce(t *testing.T) {
	handler, st := newTestHandler(t)

	rec := graphql(t, handler, commentQuery, `{"input":{"subjectId":"ISSUE_stub","body":"run `+"run-1"+` finished"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("comment HTTP = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	comments, ok := card(t, st)["comments"].([]string)
	if !ok || len(comments) != 1 {
		t.Fatalf("comments = %v, want one", card(t, st)["comments"])
	}
	if !strings.Contains(comments[0], "run-1") {
		t.Fatalf("comment = %q, want the body", comments[0])
	}
}

// The failure injection is what lets the acceptance prove the unconfirmed
// path, so a fault must be consumed exactly as instructed.
func TestInjectedFaultIsConsumedOnceThenClears(t *testing.T) {
	handler, st := newTestHandler(t)
	fail := httptest.NewRequest(http.MethodPost, "/_fail",
		strings.NewReader(`{"op":"move","code":504,"times":1}`))
	failRec := httptest.NewRecorder()
	handler.ServeHTTP(failRec, fail)
	if failRec.Code != http.StatusOK {
		t.Fatalf("_fail HTTP = %d, want 200", failRec.Code)
	}

	first := graphql(t, handler, moveQuery, moveVars("OPT_review"))
	if first.Code != http.StatusGatewayTimeout {
		t.Fatalf("first move HTTP = %d, want 504", first.Code)
	}
	if got := card(t, st)["column"]; got != "Todo" {
		t.Fatalf("column = %v, want Todo after an injected failure", got)
	}

	second := graphql(t, handler, moveQuery, moveVars("OPT_review"))
	if second.Code != http.StatusOK {
		t.Fatalf("second move HTTP = %d, want 200", second.Code)
	}
	if got := card(t, st)["column"]; got != "Review" {
		t.Fatalf("column = %v, want Review once the fault is spent", got)
	}
}

// reset is how the acceptance starts the second scenario from a known card.
func TestResetRestoresTheCardAndClearsFaults(t *testing.T) {
	handler, st := newTestHandler(t)
	graphql(t, handler, moveQuery, moveVars("OPT_blocked"))
	graphql(t, handler, commentQuery, `{"input":{"subjectId":"ISSUE_stub","body":"run-1"}}`)
	req := httptest.NewRequest(http.MethodPost, "/_reset", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("_reset HTTP = %d, want 200", rec.Code)
	}

	snapshot := card(t, st)
	if snapshot["column"] != "Todo" {
		t.Fatalf("column = %v, want Todo", snapshot["column"])
	}
	switch comments := snapshot["comments"].(type) {
	case nil:
	case []string:
		if len(comments) != 0 {
			t.Fatalf("comments = %v, want none", comments)
		}
	default:
		t.Fatalf("comments = %T, want none", comments)
	}
	if len(st.faults) != 0 {
		t.Fatalf("faults = %v, want cleared", st.faults)
	}
}

func TestItemQueryReportsTheCard(t *testing.T) {
	handler, _ := newTestHandler(t)

	rec := graphql(t, handler, `query ProjectItem($item: ID!) { item: node(id: $item) { ... on ProjectV2Item { id } } }`, `{"item":"PVTI_stub"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("item HTTP = %d, want 200", rec.Code)
	}
	var response struct {
		Data struct {
			Item struct {
				Project struct {
					Number int `json:"number"`
				} `json:"project"`
				Content struct {
					Comments struct {
						TotalCount int `json:"totalCount"`
					} `json:"comments"`
				} `json:"content"`
			} `json:"item"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if response.Data.Item.Project.Number != 7 {
		t.Fatalf("project number = %d, want 7", response.Data.Item.Project.Number)
	}
	if response.Data.Item.Content.Comments.TotalCount != 0 {
		t.Fatalf("comment count = %d, want 0", response.Data.Item.Content.Comments.TotalCount)
	}
}
