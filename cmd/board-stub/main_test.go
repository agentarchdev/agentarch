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

// The stub counts the column writes it took: a delivery is a report of a move
// that happened on the board, so a check that says a step wrote nothing reads
// this rather than the column, which the person's own move already changed.
func TestMoveCountsTheWritesAndResetClearsThem(t *testing.T) {
	handler, st := newTestHandler(t)

	// A move that is refused writes nothing and is not counted.
	if rec := graphql(t, handler, moveQuery, moveVars("OPT_missing")); rec.Code == http.StatusOK {
		t.Fatalf("unknown option HTTP = %d, want a refusal", rec.Code)
	}
	if got := card(t, st)["moves"]; got != 0 {
		t.Fatalf("moves = %v after a refused move, want 0", got)
	}
	if rec := graphql(t, handler, moveQuery, moveVars("OPT_review")); rec.Code != http.StatusOK {
		t.Fatalf("move HTTP = %d, want 200", rec.Code)
	}
	if got := card(t, st)["moves"]; got != 1 {
		t.Fatalf("moves = %v, want 1", got)
	}

	req := httptest.NewRequest(http.MethodPost, "/_reset", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if got := card(t, st)["moves"]; got != 0 {
		t.Fatalf("moves = %v after reset, want 0", got)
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

// The stub serves one card, so a mutation that names another card is refused.
// Without this a workflow left over from an earlier run writes to whatever card
// the board happens to hold now, which is how a stale run's handoff once
// commented on a check's card and broke the comment count it asserts.
func TestMutationsForAnotherCardAreRefused(t *testing.T) {
	handler, st := newTestHandler(t)

	stale := strings.Replace(moveVars("OPT_review"), `"PVTI_stub"`, `"PVTI_other"`, 1)
	if rec := graphql(t, handler, moveQuery, stale); rec.Code != http.StatusNotFound {
		t.Fatalf("stale move HTTP = %d, want 404", rec.Code)
	}
	if got := card(t, st)["column"]; got != "Todo" {
		t.Fatalf("column = %v, want Todo; a move for another card must write nothing", got)
	}

	staleComment := `{"input":{"subjectId":"ISSUE_other","body":"a stale run's handoff"}}`
	if rec := graphql(t, handler, commentQuery, staleComment); rec.Code != http.StatusNotFound {
		t.Fatalf("stale comment HTTP = %d, want 404", rec.Code)
	}
	if comments, _ := card(t, st)["comments"].([]string); len(comments) != 0 {
		t.Fatalf("comments = %v, want none; a comment for another card must write nothing", comments)
	}
}

// The adapter reads a card before it comments on it, so a read for another
// card must answer the null item GitHub answers for an id it does not know.
// A card workflow left over from an earlier acceptance run reads its own old
// item and, without this, was handed the card the new run holds: its reminder
// then landed in the new run's comment count. The reads are the first half of
// the guard; the mutation refusals above are the second.
func TestReadsForAnotherCardAnswerANullItem(t *testing.T) {
	handler, st := newTestHandler(t)
	st.mu.Lock()
	st.title = "This run's card"
	st.mu.Unlock()

	for _, query := range []string{
		`query ProjectItem($item: ID!) { item: node(id: $item) { ... on ProjectV2Item { id } } }`,
		`query ItemComments($item: ID!) { item: node(id: $item) { ... on ProjectV2Item { id } } }`,
	} {
		rec := graphql(t, handler, query, `{"item":"PVTI_older"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("stale read HTTP = %d, want 200", rec.Code)
		}
		var response struct {
			Data struct {
				Item any `json:"item"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode stale read: %v", err)
		}
		if response.Data.Item != nil {
			t.Fatalf("stale read answered %s, want a null item", rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "This run's card") {
			t.Fatalf("stale read carries the card: %s", rec.Body.String())
		}
	}

	// The card's own read still answers.
	rec := graphql(t, handler, `query ProjectItem($item: ID!) { item: node(id: $item) { ... on ProjectV2Item { id } } }`,
		`{"item":"PVTI_stub"}`)
	if !strings.Contains(rec.Body.String(), "This run's card") {
		t.Fatalf("the card's own read answered %s, want the card", rec.Body.String())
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

// A leader turn reads the card's text through the same item read the adapter
// uses, so the stub answers title, body and url the way an issue does.
func TestItemReadCarriesTheCardText(t *testing.T) {
	handler, st := newTestHandler(t)
	st.mu.Lock()
	st.title = "Move the widget"
	st.body = "It should move left."
	st.mu.Unlock()

	rec := graphql(t, handler, `query ProjectItem($item: ID!) { item: node(id: $item) { ... on ProjectV2Item { id } } }`,
		`{"item":"PVTI_stub"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("read HTTP = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var envelope struct {
		Data struct {
			Item struct {
				Content struct {
					TypeName string `json:"__typename"`
					Title    string `json:"title"`
					Body     string `json:"body"`
					URL      string `json:"url"`
				} `json:"content"`
			} `json:"item"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode item read: %v", err)
	}
	content := envelope.Data.Item.Content
	if content.Title != "Move the widget" || content.Body != "It should move left." ||
		content.URL != "https://example.invalid/PVTI_stub" {
		t.Fatalf("content = %+v, want the card's text", content)
	}
	if content.TypeName != "Issue" {
		t.Fatalf("__typename = %q, want Issue", content.TypeName)
	}
}

// A draft card is the typename the adapter refuses to comment on, so the stub
// can prove that branch without a live project.
func TestDraftCardReportsItsTypename(t *testing.T) {
	handler, st := newTestHandler(t)
	st.mu.Lock()
	st.draft = true
	st.mu.Unlock()

	rec := graphql(t, handler, `query ItemComments($item: ID!) { item: node(id: $item) { ... on ProjectV2Item { id } } }`,
		`{"item":"PVTI_stub"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("comments HTTP = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "ProjectV2DraftIssue") {
		t.Fatalf("draft card answered %s, want the draft typename", rec.Body.String())
	}
}
