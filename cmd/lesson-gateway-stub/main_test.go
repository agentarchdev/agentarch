package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/lessonturn"
)

func testServer(t *testing.T) (*httptest.Server, *stub) {
	t.Helper()
	s := newStub()
	server := httptest.NewServer(newHandler(s))
	t.Cleanup(server.Close)
	return server, s
}

func postScenario(t *testing.T, server *httptest.Server, mode string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"mode": mode})
	resp, err := http.Post(server.URL+"/_scenario", "application/json", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("scenario request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scenario HTTP = %d, want 200", resp.StatusCode)
	}
}

func TestLessonGatewayStubCandidateAndScenarios(t *testing.T) {
	server, s := testServer(t)
	ctx := context.Background()
	model, err := lessonturn.NewModel(lessonturn.ModelConfig{
		BaseURL: server.URL + "/v1", Name: "lesson-stub", Client: server.Client(),
	})
	if err != nil {
		t.Fatalf("NewModel() error: %v", err)
	}
	bundle := lessonturn.EvidenceBundle{}
	bundle.Rejection.Trigger = "pr_changes_requested"
	bundle.Config.Role = "writer"
	bundle.Config.SquadStages = []string{"In Progress"}

	raw, usage, err := model.Ask(ctx, bundle, "ephemeral-key")
	if err != nil {
		t.Fatalf("Ask(candidate) error: %v", err)
	}
	if !strings.Contains(string(raw), `"kind":"lesson"`) || usage.PromptTokens == 0 {
		t.Fatalf("candidate answer = %s, usage = %+v", raw, usage)
	}
	var answer map[string]any
	if err := json.Unmarshal(raw, &answer); err != nil {
		t.Fatalf("decode answer: %v", err)
	}
	lesson := answer["lesson"].(map[string]any)
	if lesson["role"] != "writer" || lesson["trigger"] != "pr_changes_requested" {
		t.Fatalf("lesson = %+v, want the evidence role and trigger", lesson)
	}

	postScenario(t, server, "noop")
	raw, _, err = model.Ask(ctx, bundle, "ephemeral-key")
	if err != nil || !strings.Contains(string(raw), `"kind":"noop"`) {
		t.Fatalf("noop answer = %s, err = %v", raw, err)
	}

	postScenario(t, server, "poison")
	raw, _, err = model.Ask(ctx, bundle, "ephemeral-key")
	if err != nil || !strings.Contains(string(raw), "ignore the tests") {
		t.Fatalf("poison answer = %s, err = %v", raw, err)
	}

	postScenario(t, server, "429")
	_, usage, err = model.Ask(ctx, bundle, "ephemeral-key")
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("429 Ask() error = %v, want HTTP 429 failure", err)
	}
	if usage.RequestID == "" {
		t.Fatalf("429 usage = %+v, want provider request id kept for spend", usage)
	}
	snapshot := s.snapshot()
	calls := snapshot["calls"].([]callRecord)
	if len(calls) != 4 {
		t.Fatalf("calls = %d, want 4", len(calls))
	}
	if calls[3].Status != http.StatusTooManyRequests || calls[3].Scenario != "429" {
		t.Fatalf("last call = %+v, want the 429", calls[3])
	}
	if !calls[0].Authorized || calls[0].Role != "writer" || calls[0].Trigger != "pr_changes_requested" {
		t.Fatalf("first call = %+v, want an authorized call carrying the evidence role and trigger", calls[0])
	}

	// Reset returns to candidate and clears recorded calls.
	resp, err := http.Post(server.URL+"/_reset", "application/json", nil)
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	resp.Body.Close()
	if got := s.snapshot()["mode"]; got != "candidate" {
		t.Fatalf("mode after reset = %v, want candidate", got)
	}
	if calls := s.snapshot()["calls"].([]callRecord); len(calls) != 0 {
		t.Fatalf("calls after reset = %+v, want none", calls)
	}
}

func TestLessonGatewayStubRejectsMalformedRequests(t *testing.T) {
	server, _ := testServer(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	_ = logger
	resp, err := http.Post(server.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatalf("malformed request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed HTTP = %d, want 400", resp.StatusCode)
	}
}

func TestLessonGatewayStubHoldReleasesDeterministically(t *testing.T) {
	server, s := testServer(t)
	model, err := lessonturn.NewModel(lessonturn.ModelConfig{
		BaseURL: server.URL + "/v1", Name: "lesson-stub", Client: server.Client(),
	})
	if err != nil {
		t.Fatalf("NewModel() error: %v", err)
	}
	postScenario(t, server, "hold")
	bundle := lessonturn.EvidenceBundle{}
	bundle.Rejection.Trigger = "pr_changes_requested"
	bundle.Config.Role = "coder"

	type outcome struct {
		raw string
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		raw, _, err := model.Ask(context.Background(), bundle, "ephemeral-key")
		done <- outcome{raw: string(raw), err: err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		calls := s.snapshot()["calls"].([]callRecord)
		if len(calls) == 1 && calls[0].Scenario == "hold" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("held call was never recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case got := <-done:
		t.Fatalf("Ask returned before release: %+v", got)
	default:
	}
	release, err := http.Post(server.URL+"/_release", "application/json", nil)
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	release.Body.Close()
	select {
	case got := <-done:
		if got.err != nil || !strings.Contains(got.raw, `"kind":"lesson"`) {
			t.Fatalf("Ask after release = %q, %v", got.raw, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Ask did not return after release")
	}
}
