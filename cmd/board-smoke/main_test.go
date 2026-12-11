package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeProject answers the four GraphQL operations the adapter sends, keeping
// one card in memory. It is deliberately not the board stub: the smoke test
// needs only enough state to show the tool observed each change.
type fakeProject struct {
	mu       sync.Mutex
	number   int
	column   string
	comments []string
}

var statusOptions = []struct{ ID, Name string }{
	{ID: "OPT_todo", Name: "Todo"},
	{ID: "OPT_review", Name: "Review"},
	{ID: "OPT_done", Name: "Done"},
}

func (f *fakeProject) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query     string          `json:"query"`
		Variables json.RawMessage `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	switch {
	case strings.Contains(body.Query, "updateProjectV2ItemFieldValue"):
		f.move(w, body.Variables)
	case strings.Contains(body.Query, "addComment"):
		f.comment(w, body.Variables)
	case strings.Contains(body.Query, "ItemComments"):
		f.writeItem(w, true)
	default:
		f.writeItem(w, false)
	}
}

func (f *fakeProject) move(w http.ResponseWriter, variables json.RawMessage) {
	var vars struct {
		Input struct {
			Value struct {
				OptionID string `json:"singleSelectOptionId"`
			} `json:"value"`
		} `json:"input"`
	}
	if err := json.Unmarshal(variables, &vars); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	name, ok := optionName(vars.Input.Value.OptionID)
	if !ok {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"errors": []map[string]string{{"message": "unknown option"}},
		})
		return
	}
	f.mu.Lock()
	f.column = name
	f.mu.Unlock()
	writeData(w, map[string]any{"updateProjectV2ItemFieldValue": map[string]any{
		"projectV2Item": map[string]any{"id": "PVTI_test"},
	}})
}

func (f *fakeProject) comment(w http.ResponseWriter, variables json.RawMessage) {
	var vars struct {
		Input struct {
			Body string `json:"body"`
		} `json:"input"`
	}
	if err := json.Unmarshal(variables, &vars); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.comments = append(f.comments, vars.Input.Body)
	f.mu.Unlock()
	writeData(w, map[string]any{"addComment": map[string]any{
		"commentEdge": map[string]any{"node": map[string]any{"id": "IC_new"}},
	}})
}

// writeItem answers either the item query (with the Status field and its
// options) or the comments query (with the comment bodies).
func (f *fakeProject) writeItem(w http.ResponseWriter, comments bool) {
	f.mu.Lock()
	column := f.column
	bodies := append([]string(nil), f.comments...)
	f.mu.Unlock()

	content := map[string]any{"id": "ISSUE_test"}
	if comments {
		nodes := make([]map[string]any, 0, len(bodies))
		for i, body := range bodies {
			nodes = append(nodes, map[string]any{"id": fmt.Sprintf("IC_%d", i), "body": body})
		}
		content["comments"] = map[string]any{"nodes": nodes}
	} else {
		content["comments"] = map[string]any{"totalCount": len(bodies)}
	}

	project := map[string]any{"id": "PVT_test", "number": f.number}
	if !comments {
		options := make([]map[string]any, 0, len(statusOptions))
		for _, o := range statusOptions {
			options = append(options, map[string]any{"id": o.ID, "name": o.Name})
		}
		project["field"] = map[string]any{
			"id":      "FIELD_status",
			"name":    "Status",
			"options": options,
		}
	}

	item := map[string]any{
		"id":      "PVTI_test",
		"project": project,
		"content": content,
	}
	if column != "" {
		id, _ := optionID(column)
		item["fieldValueByName"] = map[string]any{"name": column, "optionId": id}
	}
	writeData(w, map[string]any{"item": item})
}

func optionID(name string) (string, bool) {
	for _, o := range statusOptions {
		if o.Name == name {
			return o.ID, true
		}
	}
	return "", false
}

func optionName(id string) (string, bool) {
	for _, o := range statusOptions {
		if o.ID == id {
			return o.Name, true
		}
	}
	return "", false
}

func writeData(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// clearSettings unsets every variable the tool reads, so the developer's own
// environment cannot reach a test.
func clearSettings(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"BOARD_API_URL",
		"SMOKE_TOKEN",
		"SMOKE_APP_ID",
		"SMOKE_INSTALLATION_ID",
		"SMOKE_PRIVATE_KEY_FILE",
		"SMOKE_PROJECT",
		"SMOKE_ITEM",
		"SMOKE_COLUMN",
		"SMOKE_MARKER",
		"SMOKE_RESTORE_COLUMN",
	} {
		t.Setenv(name, "")
	}
}

func setValidSettings(t *testing.T) {
	t.Helper()
	t.Setenv("SMOKE_TOKEN", "secret-token")
	t.Setenv("SMOKE_PROJECT", "7")
	t.Setenv("SMOKE_ITEM", "PVTI_test")
	t.Setenv("SMOKE_COLUMN", "Review")
	t.Setenv("SMOKE_MARKER", "board-smoke-test")
}

func TestLoadConfigValidatesItsInput(t *testing.T) {
	cases := []struct {
		name     string
		override map[string]string
		want     string
	}{
		{"missing project", map[string]string{"SMOKE_PROJECT": ""}, "SMOKE_PROJECT"},
		{"missing item", map[string]string{"SMOKE_ITEM": ""}, "SMOKE_ITEM"},
		{"missing column", map[string]string{"SMOKE_COLUMN": ""}, "SMOKE_COLUMN"},
		{"no credentials", map[string]string{"SMOKE_TOKEN": ""}, "SMOKE_APP_ID"},
		{"restore column with surrounding whitespace", map[string]string{"SMOKE_RESTORE_COLUMN": " Done"}, "SMOKE_RESTORE_COLUMN"},
		{"restore column on two lines", map[string]string{"SMOKE_RESTORE_COLUMN": "Done\nNext"}, "SMOKE_RESTORE_COLUMN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearSettings(t)
			setValidSettings(t)
			for name, value := range tc.override {
				t.Setenv(name, value)
			}
			_, err := loadConfig()
			if err == nil {
				t.Fatalf("loadConfig() = nil error, want one naming %s", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to name %s", err, tc.want)
			}
		})
	}
}

func TestLoadConfigLetsTheTokenWin(t *testing.T) {
	clearSettings(t)
	setValidSettings(t)
	t.Setenv("SMOKE_APP_ID", "1")
	t.Setenv("SMOKE_INSTALLATION_ID", "2")
	t.Setenv("SMOKE_PRIVATE_KEY_FILE", "key.pem")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.Token != "secret-token" {
		t.Fatalf("token = %q, want the static token", cfg.Token)
	}
}

// resolveToken is where the tool says the token wins, so the note belongs to
// its test. It must not print the token itself.
func TestResolveTokenPrefersTheStaticToken(t *testing.T) {
	var stderr bytes.Buffer
	token, err := resolveToken(context.Background(), settings{
		Token: "secret-token",
		AppID: "1",
	}, http.DefaultClient, &stderr)
	if err != nil {
		t.Fatalf("resolveToken: %v", err)
	}
	if token != "secret-token" {
		t.Fatalf("token = %q, want the static token", token)
	}
	if !strings.Contains(stderr.String(), "ignored") {
		t.Fatalf("stderr = %q, want a note that the App fields are ignored", stderr.String())
	}
	if strings.Contains(stderr.String(), "secret-token") {
		t.Fatalf("stderr leaked the token: %q", stderr.String())
	}
}

func TestSmokeRunReportsEveryStep(t *testing.T) {
	clearSettings(t)
	fake := &fakeProject{number: 7, column: "Todo"}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	t.Setenv("BOARD_API_URL", srv.URL)
	setValidSettings(t)

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), cfg, &stdout, &stderr); err != nil {
		t.Fatalf("run: %v\nstderr:\n%s", err, stderr.String())
	}

	var got report
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode stdout %q: %v", stdout.String(), err)
	}
	want := report{
		API:              srv.URL,
		Project:          "7",
		Item:             "PVTI_test",
		ColumnBefore:     "Todo",
		MovedTo:          "Review",
		ColumnAfter:      "Review",
		HasCommentBefore: false,
		HasCommentAfter:  true,
		RestoredTo:       "Todo",
		ColumnFinal:      "Todo",
		Marker:           "board-smoke-test",
	}
	if got != want {
		t.Fatalf("report = %+v, want %+v", got, want)
	}

	fake.mu.Lock()
	column := fake.column
	comments := append([]string(nil), fake.comments...)
	fake.mu.Unlock()
	if column != "Todo" {
		t.Fatalf("final column on the server = %q, want Todo", column)
	}
	if len(comments) != 1 {
		t.Fatalf("comments = %v, want exactly one", comments)
	}
	if !strings.Contains(comments[0], "board-smoke-test") || !strings.Contains(comments[0], "Review") {
		t.Fatalf("comment = %q, want the marker and the column", comments[0])
	}

	// stdout is the pasteable line: one JSON object, no progress and no
	// credential. Progress belongs to stderr.
	if strings.Contains(stdout.String(), "step ") {
		t.Fatalf("stdout carried a progress line: %q", stdout.String())
	}
	if strings.Contains(stdout.String(), "secret-token") || strings.Contains(stderr.String(), "secret-token") {
		t.Fatalf("the token appeared in output:\nstdout: %s\nstderr: %s", stdout.String(), stderr.String())
	}
	if strings.Count(strings.TrimSpace(stdout.String()), "\n") != 0 {
		t.Fatalf("stdout = %q, want one line", stdout.String())
	}
}

func TestSmokeRunLeavesTheCardWhenRestoreIsNone(t *testing.T) {
	clearSettings(t)
	fake := &fakeProject{number: 7, column: "Todo"}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	t.Setenv("BOARD_API_URL", srv.URL)
	setValidSettings(t)
	t.Setenv("SMOKE_RESTORE_COLUMN", "none")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), cfg, &stdout, &stderr); err != nil {
		t.Fatalf("run: %v\nstderr:\n%s", err, stderr.String())
	}

	var got report
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode stdout %q: %v", stdout.String(), err)
	}
	if got.RestoredTo != "none" {
		t.Fatalf("restored_to = %q, want none", got.RestoredTo)
	}
	if got.ColumnFinal != "Review" {
		t.Fatalf("column_final = %q, want Review", got.ColumnFinal)
	}

	fake.mu.Lock()
	column := fake.column
	fake.mu.Unlock()
	if column != "Review" {
		t.Fatalf("final column on the server = %q, want Review", column)
	}
}

// A missing column must fail before anything is written: the adapter's Move
// resolves the option first, so the card stays where it was.
func TestSmokeRunRefusesAnUnknownColumnBeforeMoving(t *testing.T) {
	clearSettings(t)
	fake := &fakeProject{number: 7, column: "Todo"}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	t.Setenv("BOARD_API_URL", srv.URL)
	setValidSettings(t)
	t.Setenv("SMOKE_COLUMN", "Nope")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	var stdout, stderr bytes.Buffer
	err = run(context.Background(), cfg, &stdout, &stderr)
	if err == nil {
		t.Fatal("run() = nil error, want a failure")
	}
	if !strings.Contains(err.Error(), "step 3/7") || !strings.Contains(err.Error(), "column not found") {
		t.Fatalf("error = %q, want step 3 and the missing column", err)
	}

	fake.mu.Lock()
	column := fake.column
	comments := append([]string(nil), fake.comments...)
	fake.mu.Unlock()
	if column != "Todo" || len(comments) != 0 {
		t.Fatalf("server state = column %q, %d comments; want Todo and none", column, len(comments))
	}

	// The report is still written, so the person can see the read that
	// succeeded before the refusal.
	var got report
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode stdout %q: %v", stdout.String(), err)
	}
	if got.ColumnBefore != "Todo" || got.MovedTo != "Nope" {
		t.Fatalf("report = %+v, want the observed column and the attempted one", got)
	}
}

// The App path mints from the REST base and then calls GraphQL on the same
// base. One base serves both, so this test is why the derivation is not
// duplicated by hand in the tool.
func TestSmokeRunMintsAnAppToken(t *testing.T) {
	clearSettings(t)

	fake := &fakeProject{number: 7, column: "Todo"}
	var mu sync.Mutex
	var graphqlAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("/app/installations/42/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			http.Error(w, "no assertion", http.StatusUnauthorized)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]string{"token": "minted-token"})
	})
	mux.HandleFunc("/graphql", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		graphqlAuth = r.Header.Get("Authorization")
		mu.Unlock()
		fake.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	keyPath := filepath.Join(t.TempDir(), "app.pem")
	encoded := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	if err := os.WriteFile(keyPath, encoded, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}

	t.Setenv("BOARD_API_URL", srv.URL)
	setValidSettings(t)
	t.Setenv("SMOKE_TOKEN", "")
	t.Setenv("SMOKE_APP_ID", "123456")
	t.Setenv("SMOKE_INSTALLATION_ID", "42")
	t.Setenv("SMOKE_PRIVATE_KEY_FILE", keyPath)

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), cfg, &stdout, &stderr); err != nil {
		t.Fatalf("run: %v\nstderr:\n%s", err, stderr.String())
	}

	mu.Lock()
	auth := graphqlAuth
	mu.Unlock()
	if auth != "Bearer minted-token" {
		t.Fatalf("GraphQL Authorization = %q, want the minted token", auth)
	}
	if !strings.Contains(stderr.String(), "minted an App installation token") {
		t.Fatalf("stderr = %q, want the minting note", stderr.String())
	}

	// The key is read from disk, never echoed, not even its PEM header.
	for _, output := range []string{stdout.String(), stderr.String()} {
		if strings.Contains(output, "PRIVATE KEY") || strings.Contains(output, string(encoded)) {
			t.Fatalf("private key material appeared in output: %q", output)
		}
	}
}
