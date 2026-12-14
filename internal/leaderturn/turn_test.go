package leaderturn

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/litellm"
)

type fakeKeys struct {
	mu       sync.Mutex
	requests []litellm.GenerateRequest
	minted   []string
	deleted  []string
	spend    float64
	infoErr  error
	delErr   error
	// logged is what the spend log answers for a request id, misses is how many
	// reads answer "not yet written" before the row lands, and spendLookup
	// records the ids the turn asked for.
	logged      map[string]float64
	misses      int
	spendErr    error
	spendLookup []string
}

func (f *fakeKeys) Spend(_ context.Context, req litellm.SpendRequest) (litellm.SpendRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spendLookup = append(f.spendLookup, req.RequestID)
	if f.spendErr != nil {
		return litellm.SpendRecord{}, f.spendErr
	}
	if f.misses > 0 {
		f.misses--
		return litellm.SpendRecord{}, nil
	}
	usd, ok := f.logged[req.RequestID]
	if !ok {
		return litellm.SpendRecord{}, nil
	}
	return litellm.SpendRecord{Found: true, USD: usd, RequestID: req.RequestID}, nil
}

func (f *fakeKeys) Generate(_ context.Context, req litellm.GenerateRequest) (litellm.Generated, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	key := "sk-" + req.Alias
	f.minted = append(f.minted, key)
	return litellm.Generated{Key: key, Alias: req.Alias, Expires: time.Now().Add(req.Duration)}, nil
}

func (f *fakeKeys) Info(context.Context, string) (litellm.KeyInfo, error) {
	if f.infoErr != nil {
		return litellm.KeyInfo{}, f.infoErr
	}
	return litellm.KeyInfo{Spend: f.spend, MaxBudget: 0.05}, nil
}

func (f *fakeKeys) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.delErr != nil {
		return f.delErr
	}
	f.deleted = append(f.deleted, key)
	return nil
}

type fakeCardBoard struct {
	card board.Card
	err  error
}

func (f fakeCardBoard) Read(context.Context, board.ItemRef) (board.Item, error) {
	return board.Item{}, errors.New("fakeCardBoard: Read is not used")
}

func (f fakeCardBoard) Move(context.Context, board.ItemRef, string) error {
	return errors.New("fakeCardBoard: Move is not used")
}

func (f fakeCardBoard) Comment(context.Context, board.ItemRef, string, string) error {
	return errors.New("fakeCardBoard: Comment is not used")
}

func (f fakeCardBoard) ReadCard(context.Context, board.ItemRef) (board.Card, error) {
	return f.card, f.err
}

func testTurn(t *testing.T, keys litellm.Client, adapter board.CardReader, decision string) *Turn {
	t.Helper()
	server := answerServer(t, decision)
	model, err := NewModel(ModelConfig{BaseURL: server.URL + "/v1", Client: server.Client()})
	if err != nil {
		t.Fatalf("NewModel() unexpected error: %v", err)
	}
	return &Turn{
		Model: model,
		Keys:  keys,
		Boards: func(context.Context, string) (board.Board, error) {
			if adapter == nil {
				return nil, nil
			}
			return adapterBoard{adapter}, nil
		},
	}
}

// adapterBoard gives BoardFor a board that also reads cards.
type adapterBoard struct{ reader board.CardReader }

func (adapterBoard) Read(context.Context, board.ItemRef) (board.Item, error) {
	return board.Item{}, nil
}
func (adapterBoard) Move(context.Context, board.ItemRef, string) error { return nil }
func (adapterBoard) Comment(context.Context, board.ItemRef, string, string) error {
	return nil
}
func (a adapterBoard) ReadCard(ctx context.Context, ref board.ItemRef) (board.Card, error) {
	return a.reader.ReadCard(ctx, ref)
}

func testRequest() TurnRequest {
	return TurnRequest{
		Workspace:     "ws",
		Project:       "7",
		Item:          "PVTI_1",
		Column:        "intake",
		Actor:         "alice",
		ClaimID:       "card-ws-7-PVTI_1",
		PolicyVersion: "v1",
		TurnNumber:    1,
		Leader: LeaderConfig{
			Agent: "lead", Model: "deepseek-flash", Instructions: "workspace prompt: plan small",
		},
		Roster: []Role{{Role: "writer", Agent: "coder"}},
		Limits: Limits{MaxChildren: 4, MaxDepth: 3, BudgetUSD: 1},
		Budget: Budget{CapUSD: 1, SpentUSD: 0, RemainingUSD: 1},
	}
}

// One turn mints one key, calls once, reads the priced spend, revokes the key,
// and reports all three so the card can record what the turn cost.
func TestTurnRecordsItsSpendAndRevokesItsKey(t *testing.T) {
	payload, _ := json.Marshal(validDecision())
	keys := &fakeKeys{spend: 0.0123}
	turn := testTurn(t, keys, fakeCardBoard{card: board.Card{Title: "Move the widget"}}, string(payload))

	result, err := turn.Run(context.Background(), testRequest())
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if result.Failure != FailureNone {
		t.Fatalf("turn failed: %s: %s", result.Failure, result.Detail)
	}
	if result.Decision.Kind != KindPlan || result.Decision.Plan == nil {
		t.Fatalf("decision = %+v, want the plan the model answered", result.Decision)
	}
	if !result.SpendKnown || result.SpendUSD != 0.0123 {
		t.Fatalf("spend = %v (known %v), want the key's priced spend", result.SpendUSD, result.SpendKnown)
	}
	if result.KeyAlias != "leader-card-ws-7-PVTI_1-t1" {
		t.Fatalf("key alias = %q, want the claim and turn", result.KeyAlias)
	}
	if len(keys.requests) != 1 || keys.requests[0].MaxBudget <= 0 || keys.requests[0].MaxBudget > DefaultTurnBudgetUSD {
		t.Fatalf("minted keys = %+v, want one capped at the turn budget", keys.requests)
	}
	if len(keys.deleted) != 1 || keys.deleted[0] != keys.minted[0] {
		t.Fatalf("deleted = %v, want the key it minted (%v)", keys.deleted, keys.minted)
	}
	if !result.KeyRevoked {
		t.Fatal("turn did not report the key as revoked")
	}
	if result.BriefDigest == "" {
		t.Fatal("turn did not digest the brief it sent")
	}
	if result.Model != "deepseek-flash" {
		t.Fatalf("model = %q, want the pinned model", result.Model)
	}
}

// Lessons are user-message context: the user JSON carries the refs and text,
// the system prompt and trusted instructions never contain them, and the turn
// result records the cited refs and the lesson digest.
func TestTurnPlacesLessonsInTheUserMessageOnly(t *testing.T) {
	payload, _ := json.Marshal(validDecision())
	server, seen := capturingServer(t, string(payload))
	model, err := NewModel(ModelConfig{BaseURL: server.URL + "/v1", Client: server.Client()})
	if err != nil {
		t.Fatalf("NewModel() unexpected error: %v", err)
	}
	keys := &fakeKeys{spend: 0.005}
	turn := &Turn{
		Model: model, Keys: keys,
		Boards: func(context.Context, string) (board.Board, error) {
			return adapterBoard{fakeCardBoard{card: board.Card{Title: "Move the widget"}}}, nil
		},
	}
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	guidance := testLesson("L-GUIDANCE01", lesson.RoleLeader, "intake",
		"Add the unknown-key test beside the loader change.")
	req := testRequest()
	req.Stage = "intake"
	req.Lessons = []lesson.Lesson{guidance}
	req.Now = now

	result, err := turn.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if result.Failure != FailureNone {
		t.Fatalf("turn failed: %s: %s", result.Failure, result.Detail)
	}
	if len(seen.messages) != 2 {
		t.Fatalf("messages = %+v, want system and user", seen.messages)
	}
	system, user := seen.messages[0], seen.messages[1]
	if system.Role != "system" || !strings.Contains(system.Content, "workspace prompt: plan small") {
		t.Fatalf("system message = %+v, want the trusted instructions", system)
	}
	if strings.Contains(system.Content, guidance.Text) || strings.Contains(system.Content, guidance.ID) {
		t.Fatalf("lesson leaked into the system prompt: %s", system.Content)
	}
	if user.Role != "user" || !strings.Contains(user.Content, guidance.ID) ||
		!strings.Contains(user.Content, guidance.Text) || !strings.Contains(user.Content, "alice") {
		t.Fatalf("user message = %+v, want the lesson ref and text", user)
	}
	if len(result.Lessons) != 1 || result.Lessons[0].ID != guidance.ID ||
		result.Lessons[0].Digest != guidance.Digest || result.Lessons[0].ReviewedBy != "alice" {
		t.Fatalf("result lessons = %+v, want the cited ref", result.Lessons)
	}
	if result.LessonsDigest != lessonsDigest(NewBrief(BriefInput{
		Lessons: req.Lessons, Role: lesson.RoleLeader, Stage: req.Stage, Now: now,
	}).Lessons) {
		t.Fatalf("lessons digest = %q, want the digest of the selected lessons", result.LessonsDigest)
	}
	if result.BriefDigest == "" || result.LessonsDigest == "" {
		t.Fatalf("digests = brief %q lessons %q, want both recorded", result.BriefDigest, result.LessonsDigest)
	}
}

// A failed model call still reports its spend and still revokes the key: the
// cost of a turn that produced nothing must not be the one cost nobody sees.
func TestTurnRecordsSpendWhenTheModelFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream refused"}}`))
	}))
	defer server.Close()
	model, err := NewModel(ModelConfig{BaseURL: server.URL + "/v1", Client: server.Client()})
	if err != nil {
		t.Fatalf("NewModel() unexpected error: %v", err)
	}
	keys := &fakeKeys{spend: 0.004}
	turn := &Turn{
		Model: model, Keys: keys,
		Boards: func(context.Context, string) (board.Board, error) {
			return adapterBoard{fakeCardBoard{card: board.Card{Title: "Move the widget"}}}, nil
		},
	}

	result, err := turn.Run(context.Background(), testRequest())
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if result.Failure != FailureModel {
		t.Fatalf("failure = %q, want %q", result.Failure, FailureModel)
	}
	if !result.SpendKnown || result.SpendUSD != 0.004 {
		t.Fatalf("spend = %v (known %v), want the failed call's spend recorded", result.SpendUSD, result.SpendKnown)
	}
	if !result.KeyRevoked || len(keys.deleted) != 1 {
		t.Fatal("a failed turn left its key behind")
	}
}

// A card with nothing left to spend is refused before a key exists, so a broken
// budget costs nothing.
func TestTurnRefusesWithoutBudget(t *testing.T) {
	keys := &fakeKeys{}
	turn := testTurn(t, keys, fakeCardBoard{card: board.Card{Title: "Move the widget"}}, `{"kind":"noop"}`)
	req := testRequest()
	req.Budget = Budget{CapUSD: 1, SpentUSD: 1, RemainingUSD: 0}

	result, err := turn.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if result.Failure != FailureNoBudget {
		t.Fatalf("failure = %q, want %q", result.Failure, FailureNoBudget)
	}
	if len(keys.requests) != 0 {
		t.Fatalf("minted %d keys for a refused turn, want none", len(keys.requests))
	}
}

// A card the board cannot read is a board failure, again before a key exists.
func TestTurnRecordsABoardFailure(t *testing.T) {
	keys := &fakeKeys{}
	turn := testTurn(t, keys, fakeCardBoard{err: errors.New("board: access denied")}, `{"kind":"noop"}`)

	result, err := turn.Run(context.Background(), testRequest())
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if result.Failure != FailureBoard || result.Detail == "" {
		t.Fatalf("failure = %q (%q), want a board failure with a detail", result.Failure, result.Detail)
	}
	if len(keys.requests) != 0 {
		t.Fatalf("minted %d keys without reading the card, want none", len(keys.requests))
	}
}

// LiteLLM books spend after the call completes, so a zero read the moment it
// returns means "not priced yet". Reporting it as a known zero would claim the
// turn was free, which is the opposite of an honest cost record.
func TestTurnReportsAZeroReadingAsNotYetPriced(t *testing.T) {
	payload, _ := json.Marshal(validDecision())
	keys := &fakeKeys{spend: 0}
	turn := testTurn(t, keys, fakeCardBoard{card: board.Card{Title: "Move the widget"}}, string(payload))

	result, err := turn.Run(context.Background(), testRequest())
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if result.SpendKnown {
		t.Fatal("a zero reading was reported as a known spend")
	}
	if result.SpendUSD != 0 {
		t.Fatalf("spend = %v, want nothing claimed", result.SpendUSD)
	}
	// The tokens are what the provider did report, so they are kept.
	if result.PromptTokens == 0 && result.CompletionTokens == 0 {
		t.Fatal("turn dropped the token counts the provider reported")
	}
}

// An unreadable spend is reported as unknown rather than as zero: a person
// reading the record must be able to tell "free" from "not measured".
func TestTurnReportsUnknownSpend(t *testing.T) {
	payload, _ := json.Marshal(validDecision())
	keys := &fakeKeys{infoErr: errors.New("litellm: unavailable")}
	turn := testTurn(t, keys, fakeCardBoard{card: board.Card{Title: "Move the widget"}}, string(payload))

	result, err := turn.Run(context.Background(), testRequest())
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if result.SpendKnown {
		t.Fatalf("spend reported as known (%v) after Info failed", result.SpendUSD)
	}
	if !result.KeyRevoked {
		t.Fatal("a turn that could not read its spend did not revoke its key")
	}
}

// The key's own total is zero until the proxy books the call, so the turn reads
// the priced row from the spend log by the request id the completion returned.
func TestTurnPricesItselfFromTheSpendLog(t *testing.T) {
	payload, _ := json.Marshal(validDecision())
	keys := &fakeKeys{spend: 0, logged: map[string]float64{"req-42": 0.000491418}}
	turn := testTurn(t, keys, fakeCardBoard{card: board.Card{Title: "Move the widget"}}, string(payload))
	// The fake model answers with the proxy's request id.
	turn.Model = withRequestID(t, turn.Model, "req-42")

	result, err := turn.Run(context.Background(), testRequest())
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if !result.SpendKnown || result.SpendUSD != 0.000491418 {
		t.Fatalf("spend = %v (known %v), want the priced row from the spend log",
			result.SpendUSD, result.SpendKnown)
	}
	if result.SpendSource != SpendSourceLog {
		t.Fatalf("spend source = %q, want %q", result.SpendSource, SpendSourceLog)
	}
	if len(keys.spendLookup) != 1 || keys.spendLookup[0] != "req-42" {
		t.Fatalf("spend lookups = %v, want one for the request id", keys.spendLookup)
	}
}

// A spend log that is down is bookkeeping, not the turn: the decision stands,
// the key is still revoked, and the record says the spend is unknown.
func TestTurnSurvivesAnUnreadableSpendLog(t *testing.T) {
	payload, _ := json.Marshal(validDecision())
	keys := &fakeKeys{spend: 0, spendErr: errors.New("litellm: unavailable")}
	turn := testTurn(t, keys, fakeCardBoard{card: board.Card{Title: "Move the widget"}}, string(payload))
	turn.Model = withRequestID(t, turn.Model, "req-9")

	result, err := turn.Run(context.Background(), testRequest())
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if result.Failure != FailureNone || result.Decision.Kind != KindPlan {
		t.Fatalf("turn = %+v, want the decision kept", result)
	}
	if result.SpendKnown || result.SpendUSD != 0 {
		t.Fatalf("spend = %v (known %v), want it left unclaimed", result.SpendUSD, result.SpendKnown)
	}
	if !result.KeyRevoked {
		t.Fatal("a turn that could not price itself left its key behind")
	}
}

// A key total that already answers is the cheaper read, so the spend log is not
// asked at all.
func TestTurnPrefersTheKeyTotal(t *testing.T) {
	payload, _ := json.Marshal(validDecision())
	keys := &fakeKeys{spend: 0.004, logged: map[string]float64{"req-1": 0.004}}
	turn := testTurn(t, keys, fakeCardBoard{card: board.Card{Title: "Move the widget"}}, string(payload))
	turn.Model = withRequestID(t, turn.Model, "req-1")

	result, err := turn.Run(context.Background(), testRequest())
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if !result.SpendKnown || result.SpendSource != SpendSourceKey {
		t.Fatalf("spend = %+v, want the key's own total", result)
	}
	if len(keys.spendLookup) != 0 {
		t.Fatalf("spend lookups = %v, want none when the key already answers", keys.spendLookup)
	}
}

// withRequestID makes the fake model report the proxy's request id, which is
// what a real completion carries.
func withRequestID(t *testing.T, model *Model, requestID string) *Model {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		payload, _ := json.Marshal(validDecision())
		encoded, _ := json.Marshal(string(payload))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + requestID + `","choices":[{"message":{"content":` + string(encoded) + `}}],
			"usage":{"prompt_tokens":120,"completion_tokens":45}}`))
	}))
	t.Cleanup(server.Close)
	patched, err := NewModel(ModelConfig{BaseURL: server.URL + "/v1", Client: server.Client()})
	if err != nil {
		t.Fatalf("NewModel() unexpected error: %v", err)
	}
	return patched
}

// The proxy books a request a moment after the completion returns, so the read
// waits for the row instead of taking the first miss for an answer.
func TestTurnWaitsForTheSpendRowToLand(t *testing.T) {
	payload, _ := json.Marshal(validDecision())
	keys := &fakeKeys{spend: 0, logged: map[string]float64{"req-late": 0.0007}, misses: 2}
	turn := testTurn(t, keys, fakeCardBoard{card: board.Card{Title: "Move the widget"}}, string(payload))
	turn.Model = withRequestID(t, turn.Model, "req-late")

	result, err := turn.Run(context.Background(), testRequest())
	if err != nil {
		t.Fatalf("Run() unexpected error: %v", err)
	}
	if !result.SpendKnown || result.SpendUSD != 0.0007 || result.SpendSource != SpendSourceLog {
		t.Fatalf("spend = %v (known %v, source %q), want the row that landed late",
			result.SpendUSD, result.SpendKnown, result.SpendSource)
	}
	if len(keys.spendLookup) != 3 {
		t.Fatalf("spend reads = %d, want 2 misses and the answer", len(keys.spendLookup))
	}
}
