package cardworkflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/testsuite"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/litellm"
)

// leaderKeys is the key client a leader turn calls: one minted key, a priced
// spend, and the delete that closes it. The key's own total and the spend log
// answer separately, because they come from different places at different
// times: spend is what the key answers, logUSD what the log answers, and
// misses how many log reads answer "not written yet".
type leaderKeys struct {
	mu       sync.Mutex
	requests []litellm.GenerateRequest
	deleted  []string
	spend    float64
	logUSD   float64
	misses   int
	logErr   error
	lookups  []string
}

func (f *leaderKeys) Generate(_ context.Context, req litellm.GenerateRequest) (litellm.Generated, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	return litellm.Generated{Key: "sk-" + req.Alias, Alias: req.Alias}, nil
}

func (f *leaderKeys) Info(context.Context, string) (litellm.KeyInfo, error) {
	return litellm.KeyInfo{Spend: f.spend, MaxBudget: 0.05}, nil
}

func (f *leaderKeys) Spend(_ context.Context, req litellm.SpendRequest) (litellm.SpendRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups = append(f.lookups, req.RequestID)
	if f.logErr != nil {
		return litellm.SpendRecord{}, f.logErr
	}
	if f.misses > 0 {
		f.misses--
		return litellm.SpendRecord{}, nil
	}
	if f.logUSD == 0 || req.RequestID == "" {
		return litellm.SpendRecord{}, nil
	}
	return litellm.SpendRecord{Found: true, USD: f.logUSD, RequestID: req.RequestID}, nil
}

func (f *leaderKeys) spendLookups() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lookups...)
}

func (f *leaderKeys) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, key)
	return nil
}

func (f *leaderKeys) mintedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// cardBoard is a board that also reads a card. Its Comment honours the marker
// the way the GitHub adapter does: a marker already on the card is not posted
// twice, which is the whole guarantee a retried mirror relies on.
type cardBoard struct {
	mu       sync.Mutex
	comments []string
	markers  map[string]bool
	draft    bool
	// failFirstComment fails the first comment after recording it, which is a
	// lost response: the comment landed, the caller could not tell.
	failFirstComment bool
	readCalls        int
}

func newCardBoard() *cardBoard {
	return &cardBoard{markers: map[string]bool{}}
}

func (b *cardBoard) Read(context.Context, board.ItemRef) (board.Item, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.readCalls++
	return board.Item{Draft: b.draft}, nil
}

func (b *cardBoard) Move(context.Context, board.ItemRef, string) error { return nil }

// Comment posts the body and confirms the marker the way the real adapter does:
// the board reads its thread back and looks for the marker inside a comment. A
// body that omits it is ErrUnconfirmed, not silence.
func (b *cardBoard) Comment(_ context.Context, _ board.ItemRef, body, marker string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.markers[marker] {
		return nil
	}
	b.markers[marker] = true
	b.comments = append(b.comments, body)
	if b.failFirstComment {
		b.failFirstComment = false
		return board.ErrUnconfirmed
	}
	if !strings.Contains(body, marker) {
		return fmt.Errorf("%w: comment marker %q was not found after posting", board.ErrUnconfirmed, marker)
	}
	return nil
}

func (b *cardBoard) ReadCard(context.Context, board.ItemRef) (board.Card, error) {
	return board.Card{Title: "Move the widget", Body: "The widget should move."}, nil
}

func (b *cardBoard) posted() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.comments...)
}

// leaderInput is a card whose intake column is a leader stage.
func leaderInput() Input {
	in := testInput()
	in.Leader = LeaderSpec{Agent: "lead", Model: "deepseek-flash", Instructions: "plan small"}
	in.Squad.Leader = "lead"
	in.Squad.Limits = factory.SquadLimits{MaxChildren: 4, MaxDepth: 3, BudgetUSD: 1}
	in.Columns["intake"] = Column{
		OptionID: "OPT_intake",
		Stage:    factory.SquadStage{Column: "intake", Action: factory.SquadActionLeader},
	}
	return in
}

// leaderActivities wires a real leader turn against a model that answers with
// the given decision.
func leaderActivities(t *testing.T, card board.Board, keys litellm.Client, decision string) *Activities {
	t.Helper()
	return leaderActivitiesWithRequestID(t, card, keys, decision, "")
}

// leaderActivitiesWithRequestID makes the gateway answer with a request id,
// which is what a real completion carries and what the spend log is keyed on.
func leaderActivitiesWithRequestID(
	t *testing.T, card board.Board, keys litellm.Client, decision, requestID string,
) *Activities {
	t.Helper()
	return leaderActivitiesQueue(t, card, keys, requestID, decision)
}

// leaderActivitiesQueue answers with the decisions in order, repeating the last
// one: a card with two leader stages runs two turns, and the second plan in a
// test is usually the one under examination.
func leaderActivitiesQueue(
	t *testing.T, card board.Board, keys litellm.Client, requestID string, decisions ...string,
) *Activities {
	t.Helper()
	var mu sync.Mutex
	var served int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		decision := decisions[len(decisions)-1]
		if served < len(decisions) {
			decision = decisions[served]
		}
		served++
		mu.Unlock()
		encoded, _ := json.Marshal(decision)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + requestID + `","choices":[{"message":{"content":` +
			string(encoded) + `}}],"usage":{"prompt_tokens":10,"completion_tokens":20}}`))
	}))
	t.Cleanup(server.Close)
	model, err := leaderturn.NewModel(leaderturn.ModelConfig{BaseURL: server.URL + "/v1", Client: server.Client()})
	if err != nil {
		t.Fatalf("NewModel() unexpected error: %v", err)
	}
	resolver := func(context.Context, string) (board.Board, error) { return card, nil }
	return &Activities{
		Creator:    &fakeCreator{},
		Deliveries: &fakeRecorder{},
		Boards:     BoardFor(resolver),
		Turns: &leaderturn.Turn{
			Model: model, Keys: keys, Boards: leaderturn.BoardFor(resolver),
		},
	}
}

func validPlanJSON() string {
	decision := leaderturn.Decision{
		Kind:   leaderturn.KindPlan,
		Reason: "one change, one reviewer",
		Plan: &leaderturn.Plan{
			Summary: "build and check the widget",
			Tasks: []leaderturn.Task{
				{Key: "build", Title: "Build it", Role: "writer", Acceptance: "the test passes", BudgetUSD: 0.1},
				{Key: "check", Title: "Check it", Role: "writer", DependsOn: []string{"build"}},
			},
		},
	}
	encoded, _ := json.Marshal(decision)
	return string(encoded)
}

// runQueryCard feeds events, queries the card while it is live, then cancels it.
func runQueryCard(t *testing.T, in Input, events []CardEvent, acts *Activities) CardState {
	t.Helper()
	return runQueryCardUntil(t, in, events, acts, 2*time.Second, 3*time.Second)
}

// runQueryCardUntil is runQueryCard with the query and cancel points named, so a
// stage that waits out the pricing settle delay can be read after it settles.
func runQueryCardUntil(
	t *testing.T, in Input, events []CardEvent, acts *Activities,
	queryAt, cancelAt time.Duration, options ...func(*testsuite.TestWorkflowEnvironment),
) CardState {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	// The environment's own timeout bounds the whole test in real time; a stage
	// that waits out the settle delay needs more than the default.
	env.SetTestTimeout(cancelAt + time.Minute)
	env.RegisterWorkflow(CardWorkflow)
	env.RegisterActivity(acts)

	var queried CardState
	var queryErr error
	env.RegisterDelayedCallback(func() {
		for _, event := range events {
			env.SignalWorkflow(SignalCardEvent, event)
		}
	}, time.Second)
	env.RegisterDelayedCallback(func() {
		value, err := env.QueryWorkflow(QueryCard)
		if err != nil {
			queryErr = err
			return
		}
		queryErr = value.Get(&queried)
	}, queryAt)
	for _, option := range options {
		option(env)
	}
	env.RegisterDelayedCallback(func() {
		env.CancelWorkflow()
	}, cancelAt)
	env.ExecuteWorkflow(CardWorkflow, in)

	if err := env.GetWorkflowError(); err != nil {
		var canceledErr interface{ isCanceledError() }
		if !errors.As(err, &canceledErr) && !strings.Contains(err.Error(), "canceled") {
			t.Fatalf("CardWorkflow() unexpected error: %v", err)
		}
	}
	if queryErr != nil {
		t.Fatalf("QueryCard() unexpected error: %v", queryErr)
	}
	return queried
}

// A valid decision is applied, recorded, and mirrored once, with the marker
// that makes a retry a no-op.
func TestLeaderStageAppliesAPlanAndMirrorsItOnce(t *testing.T) {
	card := newCardBoard()
	keys := &leaderKeys{spend: 0.0031}
	acts := leaderActivities(t, card, keys, validPlanJSON())

	state := runQueryCard(t, leaderInput(), []CardEvent{event("d1", "intake")}, acts)

	if state.Plan == nil || state.PlanVersion != 1 {
		t.Fatalf("plan = %+v (version %d), want the applied plan at v1", state.Plan, state.PlanVersion)
	}
	if len(state.Plan.Tasks) != 2 || state.Plan.Tasks[1].Depth != 2 {
		t.Fatalf("plan tasks = %+v, want two tasks with the dependency at depth 2", state.Plan.Tasks)
	}
	if len(state.Turns) != 1 {
		t.Fatalf("turns = %+v, want exactly one recorded turn", state.Turns)
	}
	turn := state.Turns[0]
	if turn.Outcome != TurnApplied || turn.PlanVersion != 1 || turn.Mirror != MirrorPosted {
		t.Fatalf("turn = %+v, want an applied turn whose mirror posted", turn)
	}
	if !turn.SpendKnown || turn.SpendUSD != 0.0031 || !turn.KeyRevoked {
		t.Fatalf("turn spend = %+v, want the priced spend of a revoked key", turn)
	}
	if turn.KeyAlias != "leader-card-ws-7-PVTI_1-t1" {
		t.Fatalf("key alias = %q, want the card and turn", turn.KeyAlias)
	}
	if state.LeaderSpendUSD != 0.0031 {
		t.Fatalf("leader spend = %v, want the turn's spend", state.LeaderSpendUSD)
	}

	posted := card.posted()
	if len(posted) != 1 {
		t.Fatalf("posted %d comments, want one plan mirror", len(posted))
	}
	marker := leaderturn.Marker("card-ws-7-PVTI_1", 1)
	if !strings.Contains(posted[0], marker) {
		t.Fatalf("comment does not carry its version marker %q:\n%s", marker, posted[0])
	}
	if !strings.Contains(posted[0], "Plan v1") || !strings.Contains(posted[0], "Build it") {
		t.Fatalf("comment is not the rendered plan:\n%s", posted[0])
	}
	if !strings.Contains(posted[0], "spend $0.0031") {
		t.Fatalf("comment does not state what the turn cost:\n%s", posted[0])
	}
	if keys.mintedCount() != 1 || len(keys.deleted) != 1 {
		t.Fatalf("minted %d keys and deleted %d, want one of each", keys.mintedCount(), len(keys.deleted))
	}
}

// An invalid decision is refused before any side effect: no plan, no comment,
// and a recorded turn naming what was wrong.
func TestLeaderStageRefusesAnInvalidDecisionWithoutWriting(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		decision string
		want     string
	}{
		{
			name:     "unknown role",
			decision: `{"kind":"plan","plan":{"tasks":[{"key":"build","title":"Build it","role":"tester"}]}}`,
			want:     "tester",
		},
		{
			name: "over fan-out",
			decision: `{"kind":"plan","plan":{"tasks":[
				{"key":"a","title":"A","role":"writer"},{"key":"b","title":"B","role":"writer"},
				{"key":"c","title":"C","role":"writer"},{"key":"d","title":"D","role":"writer"},
				{"key":"e","title":"E","role":"writer"}]}}`,
			want: "fan-out",
		},
		{
			name: "over depth",
			decision: `{"kind":"plan","plan":{"tasks":[
				{"key":"a","title":"A","role":"writer"},
				{"key":"b","title":"B","role":"writer","depends_on":["a"]},
				{"key":"c","title":"C","role":"writer","depends_on":["b"]},
				{"key":"d","title":"D","role":"writer","depends_on":["c"]}]}}`,
			want: "depth",
		},
		{
			name: "over budget",
			decision: `{"kind":"plan","plan":{"tasks":[
				{"key":"build","title":"Build it","role":"writer","budget_usd":5}]}}`,
			want: "left on the card",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			card := newCardBoard()
			keys := &leaderKeys{spend: 0.001}
			acts := leaderActivities(t, card, keys, testCase.decision)

			state := runQueryCard(t, leaderInput(), []CardEvent{event("d1", "intake")}, acts)

			if state.Plan != nil || state.PlanVersion != 0 {
				t.Fatalf("plan = %+v, want nothing applied", state.Plan)
			}
			if posted := card.posted(); len(posted) != 0 {
				t.Fatalf("posted %d comments for a refused decision, want none", len(posted))
			}
			if len(state.Turns) != 1 || state.Turns[0].Outcome != TurnRefused {
				t.Fatalf("turns = %+v, want one refused turn", state.Turns)
			}
			if !strings.Contains(state.Turns[0].Reason, testCase.want) {
				t.Fatalf("reason = %q, want one naming %q", state.Turns[0].Reason, testCase.want)
			}
			// The spend is still recorded: the call happened, so the cost is
			// the card's whether or not the decision was usable.
			if !state.Turns[0].SpendKnown || state.LeaderSpendUSD != 0.001 {
				t.Fatalf("spend = %v (turn %+v), want the refused turn's cost recorded",
					state.LeaderSpendUSD, state.Turns[0])
			}
		})
	}
}

// A draft card has no issue to comment on. The plan is kept in state and the
// comment is skipped with a stated reason, not failed.
func TestLeaderStageSkipsTheCommentOnADraftCard(t *testing.T) {
	card := newCardBoard()
	card.draft = true
	keys := &leaderKeys{spend: 0.002}
	acts := leaderActivities(t, card, keys, validPlanJSON())

	state := runQueryCard(t, leaderInput(), []CardEvent{event("d1", "intake")}, acts)

	if state.Plan == nil || state.PlanVersion != 1 {
		t.Fatalf("plan = %+v, want the plan applied to a draft card", state.Plan)
	}
	if posted := card.posted(); len(posted) != 0 {
		t.Fatalf("posted %d comments on a draft card, want none", len(posted))
	}
	turn := state.Turns[0]
	if turn.Outcome != TurnApplied {
		t.Fatalf("turn = %+v, want the decision applied", turn)
	}
	if turn.Mirror != MirrorSkippedDraft {
		t.Fatalf("mirror = %q, want %q", turn.Mirror, MirrorSkippedDraft)
	}
	if !strings.Contains(turn.MirrorNote, "draft") {
		t.Fatalf("mirror note = %q, want it to say the card is a draft", turn.MirrorNote)
	}
}

// One stage runs one leader turn: a second event in the same column is a
// duplicate move, not a request for a second paid call.
func TestOneStageRunsOneLeaderTurn(t *testing.T) {
	card := newCardBoard()
	keys := &leaderKeys{spend: 0.001}
	acts := leaderActivities(t, card, keys, validPlanJSON())

	state := runQueryCard(t, leaderInput(), []CardEvent{
		event("d1", "intake"), event("d2", "intake"),
	}, acts)

	if keys.mintedCount() != 1 {
		t.Fatalf("minted %d keys for two events in one stage, want one", keys.mintedCount())
	}
	if len(state.Turns) != 1 || state.PlanVersion != 1 {
		t.Fatalf("turns = %+v (plan v%d), want one turn", state.Turns, state.PlanVersion)
	}
}

// The mirror's guarantee is the version marker, not the workflow: the same
// version posted twice lands once, because the second call finds the marker.
func TestPlanCommentPostsOncePerVersionAcrossARetry(t *testing.T) {
	card := newCardBoard()
	acts := &Activities{
		Boards: func(context.Context, string) (board.Board, error) { return card, nil },
	}
	plan := leaderturn.Plan{Version: 1, Tasks: []leaderturn.Task{{Key: "build", Title: "Build it", Role: "writer"}}}
	request := MirrorPlanRequest{
		Card:   CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"},
		Plan:   plan,
		Marker: leaderturn.Marker("card-ws-7-PVTI_1", 1),
		Spend:  leaderturn.Spend{Model: "deepseek-flash", USD: 0.003, Known: true, KeyAlias: "leader-card-ws-7-PVTI_1-t1"},
	}

	first, err := acts.MirrorPlan(context.Background(), request)
	if err != nil {
		t.Fatalf("MirrorPlan() unexpected error: %v", err)
	}
	if first.Outcome != MirrorPosted {
		t.Fatalf("first mirror outcome = %q, want %q", first.Outcome, MirrorPosted)
	}
	second, err := acts.MirrorPlan(context.Background(), request)
	if err != nil {
		t.Fatalf("MirrorPlan() retry unexpected error: %v", err)
	}
	if second.Outcome != MirrorPosted {
		t.Fatalf("retry outcome = %q, want %q", second.Outcome, MirrorPosted)
	}
	if posted := card.posted(); len(posted) != 1 {
		t.Fatalf("posted %d comments for one version, want one", len(posted))
	}

	// A new version is a new comment: the marker differs, so it is not
	// mistaken for the plan already on the card.
	request.Plan.Version = 2
	request.Marker = leaderturn.Marker("card-ws-7-PVTI_1", 2)
	if _, err := acts.MirrorPlan(context.Background(), request); err != nil {
		t.Fatalf("MirrorPlan() for version 2 unexpected error: %v", err)
	}
	if posted := card.posted(); len(posted) != 2 {
		t.Fatalf("posted %d comments for two versions, want two", len(posted))
	}
}

// A comment whose response was lost is retried by the activity's retry policy.
// The retry must land once: the first call posted, the second finds the marker.
func TestMirrorRetryAfterALostResponseLandsOnce(t *testing.T) {
	card := newCardBoard()
	card.failFirstComment = true
	acts := &Activities{
		Boards: func(context.Context, string) (board.Board, error) { return card, nil },
	}
	request := MirrorPlanRequest{
		Card:   CardRef{Workspace: "ws", Project: "7", Item: "PVTI_1"},
		Plan:   leaderturn.Plan{Version: 1, Tasks: []leaderturn.Task{{Key: "build", Title: "Build it", Role: "writer"}}},
		Marker: leaderturn.Marker("card-ws-7-PVTI_1", 1),
	}

	if _, err := acts.MirrorPlan(context.Background(), request); !errors.Is(err, board.ErrUnconfirmed) {
		t.Fatalf("first MirrorPlan() error = %v, want the lost response to surface", err)
	}
	if _, err := acts.MirrorPlan(context.Background(), request); err != nil {
		t.Fatalf("retried MirrorPlan() unexpected error: %v", err)
	}
	if posted := card.posted(); len(posted) != 1 {
		t.Fatalf("posted %d comments across a retry, want one", len(posted))
	}
}

// The mirror never invents a marker: without one it cannot guarantee a single
// comment, so it refuses rather than guessing.
func TestMirrorNeedsAMarker(t *testing.T) {
	acts := &Activities{
		Boards: func(context.Context, string) (board.Board, error) { return newCardBoard(), nil },
	}
	if _, err := acts.MirrorPlan(context.Background(), MirrorPlanRequest{}); err == nil {
		t.Fatal("MirrorPlan() posted a plan without a version marker")
	}
}

// The proxy prices a call a few seconds after it answers, so a turn whose key
// total was still zero is priced from the spend log behind a settle delay. The
// record, the card's ledger and the mirrored comment all carry the dollars.
func TestLeaderStagePricesTheTurnFromTheSpendLog(t *testing.T) {
	card := newCardBoard()
	keys := &leaderKeys{spend: 0, logUSD: 0.000491418, misses: 3}
	acts := leaderActivitiesWithRequestID(t, card, keys, validPlanJSON(), "req-priced")

	state := runQueryCardUntil(t, leaderInput(), []CardEvent{event("d1", "intake")}, acts,
		30*time.Second, 35*time.Second)

	if len(state.Turns) != 1 {
		t.Fatalf("turns = %+v, want one", state.Turns)
	}
	turn := state.Turns[0]
	if !turn.SpendKnown || turn.SpendUSD != 0.000491418 {
		t.Fatalf("turn spend = %v (known %v), want the priced row", turn.SpendUSD, turn.SpendKnown)
	}
	if turn.SpendSource != leaderturn.SpendSourceLog {
		t.Fatalf("spend source = %q, want %q", turn.SpendSource, leaderturn.SpendSourceLog)
	}
	if state.LeaderSpendUSD != 0.000491418 {
		t.Fatalf("card spend = %v, want the priced turn", state.LeaderSpendUSD)
	}
	if turn.Outcome != TurnApplied || turn.Mirror != MirrorPosted {
		t.Fatalf("turn = %+v, want the plan applied and mirrored", turn)
	}
	if lookups := keys.spendLookups(); len(lookups) == 0 {
		t.Fatal("no spend log read was made, so the price was invented")
	}
	comments := card.posted()
	if len(comments) != 1 || !strings.Contains(comments[0], "0.00049") {
		t.Fatalf("comment = %+v, want the priced figure beside the turn", comments)
	}
}

// Pricing is bookkeeping: a spend log that is down leaves the record saying the
// price is not known yet, and the turn keeps its plan, its mirror and its
// revoke.
func TestLeaderStageKeepsTheTurnWhenPricingFails(t *testing.T) {
	card := newCardBoard()
	keys := &leaderKeys{spend: 0, logErr: errors.New("litellm: unavailable")}
	acts := leaderActivitiesWithRequestID(t, card, keys, validPlanJSON(), "req-broken")

	state := runQueryCardUntil(t, leaderInput(), []CardEvent{event("d1", "intake")}, acts,
		30*time.Second, 35*time.Second)

	turn := state.Turns[0]
	if turn.SpendKnown || turn.SpendUSD != 0 {
		t.Fatalf("turn spend = %v (known %v), want it left unclaimed", turn.SpendUSD, turn.SpendKnown)
	}
	if turn.Outcome != TurnApplied || turn.Mirror != MirrorPosted || !turn.KeyRevoked {
		t.Fatalf("turn = %+v, want the turn intact", turn)
	}
	if turn.PromptTokens != 10 || turn.CompletionTokens != 20 {
		t.Fatalf("tokens = %d/%d, want them kept beside the unknown spend",
			turn.PromptTokens, turn.CompletionTokens)
	}
	if state.Plan == nil || state.PlanVersion != 1 {
		t.Fatalf("plan = %+v, want the applied plan", state.Plan)
	}
}

func TestLeaderTurnSpendIsRecordedInLedger(t *testing.T) {
	card := newCardBoard()
	keys := &leaderKeys{spend: 0.0031}
	acts := leaderActivities(t, card, keys, validPlanJSON())
	decisions := &recordingDecisions{}
	acts.Decisions = decisions

	runQueryCard(t, leaderInput(), []CardEvent{event("d1", "intake")}, acts)

	var recorded *ledger.Entry
	for i := range decisions.entries {
		if decisions.entries[i].Kind == "leader_turn_recorded" {
			recorded = &decisions.entries[i]
			break
		}
	}
	if recorded == nil {
		t.Fatalf("decisions = %v, want leader_turn_recorded", decisions.ids())
	}
	if recorded.CardKey != "card-ws-7-PVTI_1" || recorded.RunID != "" {
		t.Fatalf("entry links = card %q run %q, want card only", recorded.CardKey, recorded.RunID)
	}
	outcome, ok := recorded.Outcome.(map[string]any)
	if !ok || outcome["spend_usd"] != 0.0031 || outcome["spend_known"] != true ||
		outcome["spend_source"] != leaderturn.SpendSourceKey || outcome["stage"] != "intake" ||
		outcome["turn"] != float64(1) || outcome["outcome"] != TurnApplied {
		t.Fatalf("leader spend outcome = %#v", recorded.Outcome)
	}
}
