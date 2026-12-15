package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLedgerCommandQueriesEachFilterAndPrintsEntriesWithoutToken(t *testing.T) {
	const token = "super-secret-token-value"
	var gotAuth, gotPath, gotQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"entries": []map[string]any{{
				"id": "intake:d-1", "kind": "intake_resolved",
				"occurred_at": "2026-04-01T12:00:00Z", "recorded_at": "2026-04-01T12:00:01Z",
				"card_key": "card-ws-1-7-PVTI_1", "run_id": "run-1",
				"pull_request_repo": "owner/repo", "pull_request_number": 42,
				"actor_kind": "github", "actor_login": "alice",
				"outcome": map[string]any{"to": "development"}, "why": "delivery accepted",
			}},
			"next_cursor": "next",
		})
	}))
	defer server.Close()
	t.Setenv("TEST_LEDGER_TOKEN", token)

	cases := []struct {
		args []string
		want string
	}{
		{[]string{"--card", "card-ws-1-7-PVTI_1", "--limit", "25"}, "card=card-ws-1-7-PVTI_1"},
		{[]string{"--run", "run-1"}, "run=run-1"},
		{[]string{"--pr", "owner/repo#42", "--cursor", "abc"}, "pull_request=owner%2Frepo%2342"},
	}
	for _, tc := range cases {
		var stdout, stderr bytes.Buffer
		args := append([]string{"--url", server.URL, "--token-env", "TEST_LEDGER_TOKEN"}, tc.args...)
		if code := run(append([]string{"ledger"}, args...), &stdout, &stderr); code != 0 {
			t.Fatalf("ledger %v = %d; stderr %s", tc.args, code, stderr.String())
		}
		if gotPath != "/v1/decisions" {
			t.Fatalf("path = %q", gotPath)
		}
		if !strings.Contains(gotQuery, tc.want) {
			t.Fatalf("query = %q, want %q", gotQuery, tc.want)
		}
		if gotAuth != "Bearer "+token {
			t.Fatalf("auth header = %q", gotAuth)
		}
		out := stdout.String()
		for _, want := range []string{"intake_resolved", "card=card-ws-1-7-PVTI_1", "run=run-1", "pr=owner/repo#42", "actor=github:alice", "why=delivery accepted"} {
			if !strings.Contains(out, want) {
				t.Fatalf("output missing %q:\n%s", want, out)
			}
		}
		lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
		if len(lines) != 2 || lines[1] != "next_cursor=next" {
			t.Fatalf("output lines = %q, want one entry line then next_cursor=next", lines)
		}
		if strings.Contains(lines[0], "next_cursor") {
			t.Fatalf("cursor was mixed into the entry line: %q", lines[0])
		}
		if strings.Contains(out, token) || strings.Contains(stderr.String(), token) {
			t.Fatal("token was printed to the terminal")
		}
	}
}

func TestLedgerCommandOmitsAnEmptyCursor(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"entries": []map[string]any{{
				"id": "intake:d-1", "kind": "intake_resolved",
				"occurred_at": "2026-04-01T12:00:00Z", "recorded_at": "2026-04-01T12:00:01Z",
				"why": "delivery accepted",
			}},
		})
	}))
	defer server.Close()
	t.Setenv("TEST_LEDGER_TOKEN", "token")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"ledger", "--url", server.URL, "--token-env", "TEST_LEDGER_TOKEN", "--card", "card-a"}, &stdout, &stderr); code != 0 {
		t.Fatalf("ledger = %d; stderr %s", code, stderr.String())
	}
	out := stdout.String()
	if strings.Contains(out, "next_cursor") {
		t.Fatalf("output printed a cursor when the response had none:\n%s", out)
	}
	if lines := strings.Split(strings.TrimRight(out, "\n"), "\n"); len(lines) != 1 {
		t.Fatalf("output lines = %q, want one entry line", lines)
	}
}

func TestLedgerCommandValidationAndMissingToken(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"ledger"}, &stdout, &stderr); code != 2 {
		t.Fatalf("missing filter code = %d, want 2", code)
	}
	if code := run([]string{"ledger", "--card", "a", "--run", "b"}, &stdout, &stderr); code != 2 {
		t.Fatalf("multiple filters code = %d, want 2", code)
	}
	if code := run([]string{"ledger", "--card", "a", "--limit", "201"}, &stdout, &stderr); code != 2 {
		t.Fatalf("bad limit code = %d, want 2", code)
	}
	t.Setenv("EMPTY_LEDGER_TOKEN", "")
	if code := run([]string{"ledger", "--card", "a", "--token-env", "EMPTY_LEDGER_TOKEN"}, &stdout, &stderr); code != 1 {
		t.Fatalf("empty token code = %d, want 1", code)
	}
}
