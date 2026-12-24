package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentarchdev/agentarch/internal/prread"
)

func TestLatestHumanFeedbackPicksNewestHumanAndSkipsBots(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/o/r/pulls/7/reviews":
			_, _ = w.Write([]byte(`[
				{"id":1,"state":"CHANGES_REQUESTED","body":"older review","submitted_at":"2026-12-13T10:00:00Z","user":{"login":"alice","type":"User"}},
				{"id":2,"state":"CHANGES_REQUESTED","body":"bot review","submitted_at":"2026-12-13T12:00:00Z","user":{"login":"helper[bot]","type":"Bot"}},
				{"id":3,"state":"CHANGES_REQUESTED","body":"platform review","submitted_at":"2026-12-13T12:30:00Z","user":{"login":"agentarch-board","type":"User"}}
			]`))
		case "/repos/o/r/pulls/7/comments":
			_, _ = w.Write([]byte(`[]`))
		case "/repos/o/r/issues/7/comments":
			_, _ = w.Write([]byte(`[
				{"id":10,"body":"Please fix the nil branch","created_at":"2026-12-13T13:00:00Z","user":{"login":"bob","type":"User"}},
				{"id":11,"body":"later bot comment","created_at":"2026-12-13T14:00:00Z","user":{"login":"ci-bot[bot]","type":"Bot"}}
			]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := prread.NewWithEndpoint(server.URL, prread.TokenSourceFunc(
		func(context.Context, string, string) (string, error) { return "token", nil },
	), server.Client())
	reader := prFeedbackReader{client: client}
	got, err := reader.LatestHumanFeedback(context.Background(), "ws", "o/r", 7, []string{"agentarch-board"})
	if err != nil {
		t.Fatalf("LatestHumanFeedback() error = %v", err)
	}
	if got != "Please fix the nil branch" {
		t.Fatalf("LatestHumanFeedback() = %q, want the newest human comment", got)
	}
	if strings.Contains(got, "bot") || strings.Contains(got, "platform") {
		t.Fatalf("LatestHumanFeedback() included non-human text: %q", got)
	}
}
