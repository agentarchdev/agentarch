// Command board-stub is an in-memory GitHub Projects v2 endpoint for local
// acceptance.
//
// It is a test double, not a product surface: it answers the four GraphQL
// operations the adapter sends, keeps one card in memory, and exposes the
// state at /_state so a script can assert what the platform did. Fault
// injection lets the acceptance prove the unconfirmed path without a live
// tracker.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	defaultPort  = "8080"
	projectID    = "PROJ_stub"
	statusField  = "FIELD_status"
	itemNodeID   = "PVTI_stub"
	issueNodeID  = "ISSUE_stub"
	maxBodyBytes = 1 << 20
)

type option struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// state is the single card the stub holds. Acceptance resets it between runs.
type state struct {
	mu       sync.Mutex
	number   int
	item     string
	column   string
	comments []string
	faults   map[string]fault
	// parentIssue is the issue behind the card, which child issues are
	// created in and linked under.
	parentIssue string
	// repository is where a child issue is created.
	repository string
	// children are the issues the platform created from a plan, newest last.
	children []*childIssue
	// linked is the issue ids that are sub-issues of the card, which is what
	// LinkParent confirms.
	linked map[string]bool
	// nextIssueNumber numbers the issues this stub creates.
	nextIssueNumber int
	// title, body and url are the card's content. A leader turn reads them,
	// so the stub carries text the way an issue does.
	title string
	body  string
	url   string
	// draft makes the card a project draft issue, which has no issue behind it
	// and therefore no comment target.
	draft bool
	// moves counts the successful column writes the stub has taken. A delivery
	// is the board's report of a move that already happened, not a move, so the
	// acceptance reads this counter to prove that a step which must move no
	// column moved none: a park and a refusal post a comment and leave the
	// column where it is.
	moves int
	// github is the deterministic REST surface: installation tokens, read-only
	// pull request metadata and the in-memory configuration repository.
	github *githubState
}

type fault struct {
	code  int
	times int
}

var options = []option{
	{ID: "OPT_todo", Name: "Todo"},
	{ID: "OPT_progress", Name: "In Progress"},
	{ID: "OPT_review", Name: "Review"},
	{ID: "OPT_blocked", Name: "Blocked"},
	// A gate nobody is named on. The acceptance uses it to prove an empty
	// approvers list still refuses an account the provider does not call a
	// person; a real project only needs the options its squad names.
	{ID: "OPT_signoff", Name: "Sign-off"},
	// The lesson-loop acceptance starts a coding run from this column so the
	// run carries a stage and role without changing the shell stages checks
	// 12-15 depend on. No other delivery in the script uses it.
	{ID: "OPT_coding", Name: "Coding"},
	// Check 25 drives an implement/verify pair on the same stub card without
	// changing the shell or coding stages checks 12-19 depend on.
	{ID: "OPT_implement", Name: "Implement"},
	{ID: "OPT_verify", Name: "Verify"},
}

// newState starts the stub with one card. The item id is a parameter so the
// acceptance can use a fresh card each run: the card's claim id is derived from
// it, and one stage of one claim starts one run for its lifetime, so a reused
// item id would make a second run inherit the first one's card.
func newState(projectNumber int, item string) *state {
	if item == "" {
		item = itemNodeID
	}
	return &state{
		number:          projectNumber,
		item:            item,
		column:          "Todo",
		faults:          map[string]fault{},
		title:           "Stub card",
		body:            "The stub card body.",
		url:             "https://example.invalid/" + item,
		parentIssue:     issueNodeID,
		repository:      "org/repo",
		linked:          map[string]bool{},
		nextIssueNumber: 100,
		github:          newGitHubState(),
	}
}

func (s *state) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]any{
		"project":  map[string]any{"id": projectID, "number": s.number},
		"item":     s.item,
		"column":   s.column,
		"moves":    s.moves,
		"comments": append([]string(nil), s.comments...),
		"title":    s.title,
		"body":     s.body,
		"url":      s.url,
		"draft":    s.draft,
		"github":   s.github.snapshot(),
		"children": s.childSnapshot(),
		"sub_issues": func() []string {
			out := make([]string, 0, len(s.linked))
			for id := range s.linked {
				out = append(out, id)
			}
			sort.Strings(out)
			return out
		}(),
	}
}

// unknownItem reports whether a mutation names something this board does not
// serve. The stub holds one card, so a name it does not know is a card that is
// not on the board: a real board answers that with an error rather than writing
// to whatever item it happens to hold. A workflow left over from an earlier run
// names a card from that run, and without this it would write to the current
// one. Reads are guarded the same way by requestedItem, which is what stops a
// stale card workflow's comment: the adapter reads the card before it posts.
func (s *state) unknownItem(nodeID string) (int, bool) {
	if nodeID == "" || nodeID == s.item || nodeID == issueNodeID {
		return 0, false
	}
	return http.StatusNotFound, true
}

// requestedItem decodes the item id a read names and reports whether this board
// holds it. A read for another card answers a null item, the way GitHub answers
// an id it does not know: a card workflow left over from an earlier acceptance
// run reads its own old item, and before this check the stub handed it the card
// this run holds, so its next gate reminder or comment landed on this run's
// card.
func requestedItem(st *state, raw json.RawMessage) (string, bool) {
	var vars struct {
		Item string `json:"item"`
	}
	if err := json.Unmarshal(raw, &vars); err != nil {
		return "", false
	}
	st.mu.Lock()
	held := st.item
	st.mu.Unlock()
	if vars.Item == "" || vars.Item != held {
		return "", false
	}
	return vars.Item, true
}

// takeFault consumes one injected failure for op, if any is outstanding.
func (s *state) takeFault(op string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.faults[op]
	if !ok || f.times <= 0 {
		return 0, false
	}
	f.times--
	s.faults[op] = f
	return f.code, true
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = defaultPort
	}
	number := 7
	if raw := strings.TrimSpace(os.Getenv("PROJECT_NUMBER")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			logger.Error("invalid PROJECT_NUMBER", "value", raw)
			os.Exit(1)
		}
		number = parsed
	}

	item := strings.TrimSpace(os.Getenv("ITEM_NODE_ID"))
	if item == "" {
		item = itemNodeID
	}

	st := newState(number, item)
	// A leader turn reads the card's text, so a demo can hand the stub a card
	// worth planning without a real tracker.
	if title := strings.TrimSpace(os.Getenv("CARD_TITLE")); title != "" {
		st.title = title
	}
	if body := strings.TrimSpace(os.Getenv("CARD_BODY")); body != "" {
		st.body = body
	}
	if draft := strings.TrimSpace(os.Getenv("CARD_DRAFT")); draft == "true" || draft == "1" {
		st.draft = true
	}

	addr := ":" + port
	logger.Info("board stub listening", "addr", addr, "project", number, "item", item,
		"draft", st.draft)
	server := &http.Server{Addr: addr, Handler: newHandler(logger, st)}
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("board stub stopped", "error", err)
		os.Exit(1)
	}
}

// newHandler wires the stub's routes. main and the tests share it, so a test
// exercises the same dispatch a run does.
func newHandler(logger *slog.Logger, st *state) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, r *http.Request) { serveGraphQL(logger, st, w, r) })
	mux.HandleFunc("GET /_state", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, st.snapshot()) })
	mux.HandleFunc("POST /_reset", func(w http.ResponseWriter, _ *http.Request) {
		st.mu.Lock()
		st.column = "Todo"
		st.moves = 0
		st.comments = nil
		st.faults = map[string]fault{}
		st.children = nil
		st.linked = map[string]bool{}
		st.github.reset()
		st.mu.Unlock()
		writeJSON(w, http.StatusOK, st.snapshot())
	})
	mux.HandleFunc("POST /_seed", func(w http.ResponseWriter, r *http.Request) {
		serveSeed(st, w, r)
	})
	mux.HandleFunc("/app/installations/", func(w http.ResponseWriter, r *http.Request) {
		serveGitHub(st, w, r)
	})
	mux.HandleFunc("/repos/", func(w http.ResponseWriter, r *http.Request) {
		serveGitHub(st, w, r)
	})
	mux.HandleFunc("POST /_fail", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Op    string `json:"op"`
			Code  int    `json:"code"`
			Times int    `json:"times"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Op == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "op is required"})
			return
		}
		if body.Code == 0 {
			body.Code = http.StatusBadGateway
		}
		if body.Times <= 0 {
			body.Times = 1
		}
		st.mu.Lock()
		st.faults[body.Op] = fault{code: body.Code, times: body.Times}
		st.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"op": body.Op, "code": body.Code, "times": body.Times})
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	return mux
}

// serveGraphQL dispatches on the operation text, which is what the adapter
// sends: the four operations have stable names.
func serveGraphQL(logger *slog.Logger, st *state, w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query     string          `json:"query"`
		Variables json.RawMessage `json:"variables"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&body); err != nil {
		writeGraphQLError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	switch {
	case strings.Contains(body.Query, "mutation CreateIssue"):
		handleCreateIssue(logger, st, w, body.Variables)
	case strings.Contains(body.Query, "mutation AddSubIssue"):
		handleAddSubIssue(logger, st, w, body.Variables)
	case strings.Contains(body.Query, "mutation AddItem"):
		handleAddItem(logger, st, w, body.Variables)
	case strings.Contains(body.Query, "ParentIssue"):
		handleParentIssue(st, w)
	case strings.Contains(body.Query, "ChildIssue"):
		handleChildIssue(st, w, body.Variables)
	case strings.Contains(body.Query, "ItemContent"):
		handleItemContent(st, w, body.Variables)
	case strings.Contains(body.Query, "SubIssues"):
		handleSubIssues(st, w)
	case strings.Contains(body.Query, "SearchIssues"):
		handleSearchIssues(st, w, body.Variables)
	case strings.Contains(body.Query, "updateProjectV2ItemFieldValue"):
		handleMove(logger, st, w, body.Variables)
	case strings.Contains(body.Query, "addComment"):
		handleComment(st, w, body.Variables)
	case strings.Contains(body.Query, "ItemComments"):
		handleComments(st, w, body.Variables)
	default:
		handleItem(st, w, body.Variables)
	}
}

// content is the card's content node as both item reads return it. The
// comments field differs between the two reads, so each caller adds it.
func (s *state) content() map[string]any {
	return map[string]any{
		"__typename": s.typename(),
		"title":      s.title,
		"body":       s.body,
		"url":        s.url,
		"comments":   map[string]any{"totalCount": len(s.comments)},
	}
}

// typename is what tells a draft card from an issue card.
func (s *state) typename() string {
	if s.draft {
		return "ProjectV2DraftIssue"
	}
	return "Issue"
}

func handleItem(st *state, w http.ResponseWriter, raw json.RawMessage) {
	if _, known := requestedItem(st, raw); !known {
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"item": nil}})
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()

	optionID := optionIDFor(st.column)
	data := map[string]any{
		"item": map[string]any{
			"id": st.item,
			"project": map[string]any{
				"id":     projectID,
				"number": st.number,
				"field": map[string]any{
					"id":      statusField,
					"name":    "Status",
					"options": options,
				},
			},
			"fieldValueByName": map[string]any{"name": st.column, "optionId": optionID},
			"content":          st.content(),
		},
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func handleComments(st *state, w http.ResponseWriter, raw json.RawMessage) {
	if _, known := requestedItem(st, raw); !known {
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"item": nil}})
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()

	nodes := make([]map[string]any, 0, len(st.comments))
	for index, comment := range st.comments {
		nodes = append(nodes, map[string]any{"id": fmt.Sprintf("COMMENT_%d", index+1), "body": comment})
	}
	data := map[string]any{
		"item": map[string]any{
			"id":      st.item,
			"project": map[string]any{"id": projectID, "number": st.number},
			"content": map[string]any{
				"id":         issueNodeID,
				"__typename": st.typename(),
				"title":      st.title,
				"body":       st.body,
				"url":        st.url,
				"comments":   map[string]any{"nodes": nodes},
			},
		},
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func handleMove(logger *slog.Logger, st *state, w http.ResponseWriter, raw json.RawMessage) {
	if code, injected := st.takeFault("move"); injected {
		logger.Warn("injected move failure", "code", code)
		writeGraphQLError(w, code, "injected failure")
		return
	}

	var vars struct {
		Input struct {
			FieldID string `json:"fieldId"`
			ItemID  string `json:"itemId"`
			Value   struct {
				SingleSelectOptionID string `json:"singleSelectOptionId"`
			} `json:"value"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &vars); err != nil {
		writeGraphQLError(w, http.StatusBadRequest, "invalid variables")
		return
	}
	if code, known := st.unknownItem(vars.Input.ItemID); known {
		writeGraphQLError(w, code, "item not found")
		return
	}
	column, ok := optionName(vars.Input.Value.SingleSelectOptionID)
	if !ok {
		writeGraphQLError(w, http.StatusUnprocessableEntity, "unknown option")
		return
	}

	st.mu.Lock()
	st.column = column
	st.moves++
	item := st.item
	st.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"data": map[string]any{"updateProjectV2ItemFieldValue": map[string]any{"projectV2Item": map[string]any{"id": item}}},
	})
}

func handleComment(st *state, w http.ResponseWriter, raw json.RawMessage) {
	if code, injected := st.takeFault("comment"); injected {
		writeGraphQLError(w, code, "injected failure")
		return
	}

	var vars struct {
		Input struct {
			SubjectID string `json:"subjectId"`
			Body      string `json:"body"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &vars); err != nil {
		writeGraphQLError(w, http.StatusBadRequest, "invalid variables")
		return
	}
	if code, known := st.unknownItem(vars.Input.SubjectID); known {
		writeGraphQLError(w, code, "item not found")
		return
	}
	if strings.TrimSpace(vars.Input.Body) == "" {
		writeGraphQLError(w, http.StatusUnprocessableEntity, "body is required")
		return
	}

	st.mu.Lock()
	st.comments = append(st.comments, vars.Input.Body)
	st.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"data": map[string]any{"addComment": map[string]any{"commentEdge": map[string]any{"node": map[string]any{"id": "COMMENT_new"}}}},
	})
}

// childIssue is one issue the platform created from a plan task. The stub
// keeps them so the acceptance and the unit tests can assert what the platform
// asked the tracker to create.
type childIssue struct {
	ID     string
	Number int
	Title  string
	Body   string
	URL    string
	// Item is the project item id, empty until AddItemToProject.
	Item string
}

func (s *state) childByID(id string) *childIssue {
	for _, child := range s.children {
		if child.ID == id {
			return child
		}
	}
	return nil
}

func (s *state) childByItem(item string) *childIssue {
	for _, child := range s.children {
		if child.Item == item {
			return child
		}
	}
	return nil
}

// childSnapshot is the children as /_state reports them.
func (s *state) childSnapshot() []map[string]any {
	out := make([]map[string]any, 0, len(s.children))
	for _, child := range s.children {
		out = append(out, map[string]any{
			"id":     child.ID,
			"number": child.Number,
			"title":  child.Title,
			"body":   child.Body,
			"url":    child.URL,
			"item":   child.Item,
		})
	}
	return out
}

// handleParentIssue answers the read that names the parent card's project,
// repository and issue: a child is created in the same repository and linked
// under the same issue.
func handleParentIssue(st *state, w http.ResponseWriter) {
	st.mu.Lock()
	defer st.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"item": map[string]any{
		"id":      st.item,
		"project": map[string]any{"id": projectID, "number": st.number},
		"content": map[string]any{
			"id":     st.parentIssue,
			"number": 1,
			"url":    st.url,
			"repository": map[string]any{
				"id":            "REPO_stub",
				"nameWithOwner": st.repository,
			},
		},
	}}})
}

func handleCreateIssue(logger *slog.Logger, st *state, w http.ResponseWriter, raw json.RawMessage) {
	if code, injected := st.takeFault("create_issue"); injected {
		logger.Warn("injected create-issue failure", "code", code)
		writeGraphQLError(w, code, "injected failure")
		return
	}

	var vars struct {
		Input struct {
			RepositoryID string `json:"repositoryId"`
			Title        string `json:"title"`
			Body         string `json:"body"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &vars); err != nil {
		writeGraphQLError(w, http.StatusBadRequest, "invalid variables")
		return
	}
	if strings.TrimSpace(vars.Input.Title) == "" {
		writeGraphQLError(w, http.StatusUnprocessableEntity, "title is required")
		return
	}
	if !strings.Contains(vars.Input.Body, "Child-Key: ") {
		writeGraphQLError(w, http.StatusUnprocessableEntity, "body must carry the child marker")
		return
	}

	st.mu.Lock()
	st.nextIssueNumber++
	number := st.nextIssueNumber
	child := &childIssue{
		// The durable card_issues mapping keys on the issue node id, and the
		// stub restarts per card with its own counter. Include the card item so
		// two cards' first children cannot share a node id.
		ID:     fmt.Sprintf("I_child_%s_%d", strings.TrimPrefix(st.item, "PVTI_"), number),
		Number: number,
		Title:  vars.Input.Title,
		Body:   vars.Input.Body,
		URL:    fmt.Sprintf("https://example.invalid/%s/issues/%d", st.repository, number),
	}
	st.children = append(st.children, child)
	st.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"createIssue": map[string]any{
		"issue": map[string]any{"id": child.ID, "number": child.Number, "url": child.URL},
	}}})
}

// handleChildIssue answers the read-back that confirms a created issue carries
// its marker.
func handleChildIssue(st *state, w http.ResponseWriter, raw json.RawMessage) {
	var vars struct {
		Issue string `json:"issue"`
	}
	if err := json.Unmarshal(raw, &vars); err != nil {
		writeGraphQLError(w, http.StatusBadRequest, "invalid variables")
		return
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	child := st.childByID(vars.Issue)
	if child == nil {
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"node": nil}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"node": map[string]any{
		"id":     child.ID,
		"number": child.Number,
		"url":    child.URL,
		"body":   child.Body,
	}}})
}

func handleAddItem(logger *slog.Logger, st *state, w http.ResponseWriter, raw json.RawMessage) {
	if code, injected := st.takeFault("add_item"); injected {
		logger.Warn("injected add-item failure", "code", code)
		writeGraphQLError(w, code, "injected failure")
		return
	}

	var vars struct {
		Input struct {
			ProjectID string `json:"projectId"`
			ContentID string `json:"contentId"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &vars); err != nil {
		writeGraphQLError(w, http.StatusBadRequest, "invalid variables")
		return
	}

	st.mu.Lock()
	child := st.childByID(vars.Input.ContentID)
	if child == nil {
		st.mu.Unlock()
		writeGraphQLError(w, http.StatusUnprocessableEntity, "unknown content")
		return
	}
	child.Item = "PVTI_" + child.ID
	item := child.Item
	st.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{
		"addProjectV2ItemById": map[string]any{"item": map[string]any{"id": item}},
	}})
}

// handleItemContent answers the read-back that confirms an added item belongs
// to the project and carries the issue.
func handleItemContent(st *state, w http.ResponseWriter, raw json.RawMessage) {
	var vars struct {
		Item string `json:"item"`
	}
	if err := json.Unmarshal(raw, &vars); err != nil {
		writeGraphQLError(w, http.StatusBadRequest, "invalid variables")
		return
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	child := st.childByItem(vars.Item)
	if child == nil {
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"item": nil}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"item": map[string]any{
		"id":      child.Item,
		"project": map[string]any{"id": projectID, "number": st.number},
		"content": map[string]any{"id": child.ID},
	}}})
}

func handleSubIssues(st *state, w http.ResponseWriter) {
	st.mu.Lock()
	defer st.mu.Unlock()
	ids := make([]string, 0, len(st.linked))
	for id := range st.linked {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	nodes := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		nodes = append(nodes, map[string]any{"id": id})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"node": map[string]any{
		"id":        st.parentIssue,
		"subIssues": map[string]any{"nodes": nodes},
	}}})
}

func handleAddSubIssue(logger *slog.Logger, st *state, w http.ResponseWriter, raw json.RawMessage) {
	if code, injected := st.takeFault("link"); injected {
		logger.Warn("injected link failure", "code", code)
		writeGraphQLError(w, code, "injected failure")
		return
	}

	var vars struct {
		Input struct {
			IssueID    string `json:"issueId"`
			SubIssueID string `json:"subIssueId"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &vars); err != nil {
		writeGraphQLError(w, http.StatusBadRequest, "invalid variables")
		return
	}

	st.mu.Lock()
	parent := st.parentIssue
	known := st.childByID(vars.Input.SubIssueID) != nil
	if vars.Input.IssueID == parent && known {
		st.linked[vars.Input.SubIssueID] = true
	}
	st.mu.Unlock()
	if vars.Input.IssueID != parent || !known {
		writeGraphQLError(w, http.StatusUnprocessableEntity, "unknown issue to link")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"addSubIssue": map[string]any{
		"issue":    map[string]any{"id": vars.Input.IssueID},
		"subIssue": map[string]any{"id": vars.Input.SubIssueID},
	}}})
}

// handleSearchIssues models a tracker's fuzzy search: it matches on the marker
// text, and the adapter re-checks the line before it trusts the answer.
func handleSearchIssues(st *state, w http.ResponseWriter, raw json.RawMessage) {
	var vars struct {
		Query string `json:"q"`
	}
	if err := json.Unmarshal(raw, &vars); err != nil {
		writeGraphQLError(w, http.StatusBadRequest, "invalid variables")
		return
	}
	marker := vars.Query
	if start := strings.Index(marker, "\""); start >= 0 {
		marker = marker[start+1:]
		if end := strings.Index(marker, "\""); end >= 0 {
			marker = marker[:end]
		}
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	nodes := make([]map[string]any, 0, len(st.children))
	for _, child := range st.children {
		if marker != "" && !strings.Contains(child.Body, marker) {
			continue
		}
		items := []map[string]any{}
		if child.Item != "" {
			items = append(items, map[string]any{
				"id":      child.Item,
				"project": map[string]any{"number": st.number},
			})
		}
		nodes = append(nodes, map[string]any{
			"id":           child.ID,
			"number":       child.Number,
			"url":          child.URL,
			"body":         child.Body,
			"projectItems": map[string]any{"nodes": items},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{
		"search": map[string]any{"nodes": nodes},
	}})
}

func optionIDFor(column string) string {
	for _, candidate := range options {
		if candidate.Name == column {
			return candidate.ID
		}
	}
	return ""
}

func optionName(id string) (string, bool) {
	for _, candidate := range options {
		if candidate.ID == id {
			return candidate.Name, true
		}
	}
	return "", false
}

func writeGraphQLError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"errors": []map[string]string{{"message": message}}})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
