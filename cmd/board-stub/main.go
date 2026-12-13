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
	// title, body and url are the card's content. A leader turn reads them,
	// so the stub carries text the way an issue does.
	title string
	body  string
	url   string
	// draft makes the card a project draft issue, which has no issue behind it
	// and therefore no comment target.
	draft bool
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
		number: projectNumber,
		item:   item,
		column: "Todo",
		faults: map[string]fault{},
		title:  "Stub card",
		body:   "The stub card body.",
		url:    "https://example.invalid/" + item,
	}
}

func (s *state) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]any{
		"project":  map[string]any{"id": projectID, "number": s.number},
		"item":     s.item,
		"column":   s.column,
		"comments": append([]string(nil), s.comments...),
		"title":    s.title,
		"body":     s.body,
		"draft":    s.draft,
	}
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
		st.comments = nil
		st.faults = map[string]fault{}
		st.mu.Unlock()
		writeJSON(w, http.StatusOK, st.snapshot())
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
	case strings.Contains(body.Query, "updateProjectV2ItemFieldValue"):
		handleMove(logger, st, w, body.Variables)
	case strings.Contains(body.Query, "addComment"):
		handleComment(st, w, body.Variables)
	case strings.Contains(body.Query, "ItemComments"):
		handleComments(st, w)
	default:
		handleItem(st, w)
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

func handleItem(st *state, w http.ResponseWriter) {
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

func handleComments(st *state, w http.ResponseWriter) {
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
	column, ok := optionName(vars.Input.Value.SingleSelectOptionID)
	if !ok {
		writeGraphQLError(w, http.StatusUnprocessableEntity, "unknown option")
		return
	}

	st.mu.Lock()
	st.column = column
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
			Body string `json:"body"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &vars); err != nil {
		writeGraphQLError(w, http.StatusBadRequest, "invalid variables")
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
