package cardworkflow

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/workflow"

	"github.com/agentarchdev/agentarch/internal/commentcmd"
	"github.com/agentarchdev/agentarch/internal/delivery"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/principal"
)

type captureRecorder struct {
	mu      sync.Mutex
	intakes []delivery.Intake
	seen    map[string]bool
}

func (f *captureRecorder) Record(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	if f.seen[id] {
		return false, nil
	}
	f.seen[id] = true
	return true, nil
}

func (f *captureRecorder) RecordIntake(_ context.Context, intake delivery.Intake) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	f.intakes = append(f.intakes, intake)
	if f.seen[intake.DeliveryID] {
		return false, nil
	}
	f.seen[intake.DeliveryID] = true
	return true, nil
}

func (f *captureRecorder) Handled(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seen[id], nil
}

func memberInput() Input {
	in := testInput()
	in.Members = factory.MemberDirectory{Members: []factory.Member{
		{ID: "alice", DisplayName: "Alice", GitHubLogins: []string{"alice"}},
		{ID: "bob", DisplayName: "Bob", GitHubLogins: []string{"bob"}},
	}}
	return in
}

func TestIntakeRecordCarriesResolvedPrincipalAndRunRequestedBy(t *testing.T) {
	recorder := &captureRecorder{}
	creator := &fakeCreator{}
	acts := &Activities{
		Creator: creator, Deliveries: recorder,
		Boards: boardFor(&fakeBoard{}), Claims: &scriptedClaims{},
	}
	ev := event("d1", "development")
	ev.Actor = "alice"
	ev.ActorType = "User"
	ev.Event = "projects_v2_item"
	ev.Action = "edited"
	ev.PayloadDigest = "digest-1"
	state := runQueryCard(t, memberInput(), []CardEvent{ev}, acts)
	if len(recorder.intakes) != 1 {
		t.Fatalf("intakes = %+v, want one", recorder.intakes)
	}
	intake := recorder.intakes[0]
	if intake.Principal.Kind != principal.KindMember || intake.Principal.ID != "alice" ||
		intake.Event != "projects_v2_item" || intake.Action != "edited" ||
		intake.Card.Item != "PVTI_1" || intake.PayloadDigest != "digest-1" {
		t.Fatalf("intake = %+v", intake)
	}
	if state.RequestedBy.Kind != principal.KindMember || state.RequestedBy.ID != "alice" {
		t.Fatalf("state.RequestedBy = %+v", state.RequestedBy)
	}
	if len(creator.requests) != 1 || creator.requests[0].RequestedBy.ID != "alice" {
		t.Fatalf("creator requests = %+v, want requested_by alice", creator.requests)
	}
}

// intakeOutcome returns the recorded intake_resolved outcome for a delivery,
// after the activity boundary's JSON round trip.
func intakeOutcome(t *testing.T, decisions *recordingDecisions, deliveryID string) map[string]any {
	t.Helper()
	for _, entry := range decisions.entries {
		if entry.Kind != "intake_resolved" || entry.SourceDeliveryID != deliveryID {
			continue
		}
		outcome, ok := entry.Outcome.(map[string]any)
		if !ok {
			t.Fatalf("intake_resolved outcome for %s = %T, want object", deliveryID, entry.Outcome)
		}
		return outcome
	}
	t.Fatalf("no intake_resolved decision for %s: %v", deliveryID, decisions.ids())
	return nil
}

// outcomeCommandFacts reads the command facts recorded on a delivery's
// intake_resolved ledger entry, after the activity boundary's JSON round trip.
func outcomeCommandFacts(t *testing.T, decisions *recordingDecisions, deliveryID string) delivery.CommandFacts {
	t.Helper()
	outcome := intakeOutcome(t, decisions, deliveryID)
	raw, err := json.Marshal(outcome["command"])
	if err != nil {
		t.Fatalf("encode intake_resolved command for %s: %v", deliveryID, err)
	}
	var facts delivery.CommandFacts
	if err := json.Unmarshal(raw, &facts); err != nil {
		t.Fatalf("decode intake_resolved command for %s: %v", deliveryID, err)
	}
	return facts
}

func TestIntakeRecordCarriesBoardMoveCommandFacts(t *testing.T) {
	recorder := &captureRecorder{}
	decisions := &recordingDecisions{}
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: recorder, Decisions: decisions,
		Boards: boardFor(&fakeBoard{}), Claims: &scriptedClaims{},
	}
	ev := event("d-move", "development")
	_ = runQueryCard(t, memberInput(), []CardEvent{ev}, acts)
	if len(recorder.intakes) != 1 {
		t.Fatalf("intakes = %+v, want one", recorder.intakes)
	}
	facts := recorder.intakes[0].Command
	if facts == nil || facts.Kind != "move" || facts.From != "intake" || facts.To != "development" {
		t.Fatalf("intake command facts = %+v, want move intake -> development", facts)
	}
	outcome := outcomeCommandFacts(t, decisions, "d-move")
	if outcome.Kind != "move" || outcome.From != "intake" || outcome.To != "development" {
		t.Fatalf("intake_resolved command facts = %+v, want move intake -> development", outcome)
	}
}

func TestIntakeRecordCarriesAcceptedAnswerCommandFacts(t *testing.T) {
	in := pendingQuestionInput()
	recorder := &captureRecorder{}
	decisions := &recordingDecisions{}
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: recorder, Decisions: decisions,
		Boards: boardFor(newCardBoard()),
	}
	ev := commentEvent("d-answer", "/answer q-1 other Because the slower path is safer")
	_ = runQueryCard(t, in, []CardEvent{ev}, acts)
	if len(recorder.intakes) != 1 {
		t.Fatalf("intakes = %+v, want one", recorder.intakes)
	}
	facts := recorder.intakes[0].Command
	if facts == nil || facts.Kind != "answer" || facts.QuestionID != "q-1" ||
		facts.OptionID != "other" || facts.Reason != "Because the slower path is safer" ||
		facts.CommentID != "comment-1" || facts.Repository != "agentarchdev/agentarch" ||
		!facts.Valid || facts.Problem != "" {
		t.Fatalf("intake command facts = %+v, want accepted answer facts", facts)
	}
	outcome := outcomeCommandFacts(t, decisions, "d-answer")
	if outcome.Kind != "answer" || outcome.QuestionID != "q-1" || outcome.OptionID != "other" ||
		outcome.Reason != "Because the slower path is safer" || !outcome.Valid {
		t.Fatalf("intake_resolved command facts = %+v, want accepted answer facts", outcome)
	}
	if ids := strings.Join(decisions.ids(), " "); !strings.Contains(ids, "answer:") {
		t.Fatalf("decisions = %v, want an answer_recorded entry", decisions.ids())
	}
}

// A claim-patched card recorded before command facts keeps the delivery record
// its history holds while a new delivery carries its facts. The gate is per
// delivery: the old id answers DefaultVersion, so replaying an existing history
// does not gain a command field it never recorded.
func TestIntakeCommandFactsAreGatedPerDelivery(t *testing.T) {
	previous := getVersion
	getVersion = func(_ workflow.Context, changeID string, minSupported, maxSupported workflow.Version) workflow.Version {
		if changeID == patchIntakeCommand+"d-old" {
			return minSupported
		}
		return maxSupported
	}
	t.Cleanup(func() { getVersion = previous })

	in := pendingQuestionInput()
	recorder := &captureRecorder{}
	decisions := &recordingDecisions{}
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: recorder, Decisions: decisions,
		Boards: boardFor(newCardBoard()),
	}
	old := commentEvent("d-old", "/answer q-1 a because the old path is safer")
	fresh := commentEvent("d-new", "/answer q-1 b because the new path is safer")
	_ = runQueryCard(t, in, []CardEvent{old, fresh}, acts)
	if len(recorder.intakes) != 2 {
		t.Fatalf("intakes = %+v, want two", recorder.intakes)
	}
	if recorder.intakes[0].Command != nil {
		t.Fatalf("old delivery command facts = %+v, want none on the recorded branch", recorder.intakes[0].Command)
	}
	if _, ok := intakeOutcome(t, decisions, "d-old")["command"]; ok {
		t.Fatal("old delivery outcome carries command facts, want the recorded outcome")
	}
	if recorder.intakes[1].Command == nil || recorder.intakes[1].Command.Kind != "answer" ||
		recorder.intakes[1].Command.QuestionID != "q-1" || recorder.intakes[1].Command.OptionID != "b" {
		t.Fatalf("new delivery command facts = %+v, want answer facts", recorder.intakes[1].Command)
	}
	if _, ok := intakeOutcome(t, decisions, "d-new")["command"]; !ok {
		t.Fatal("new delivery outcome has no command facts, want them recorded")
	}
}

func TestIntakeRecordCarriesMalformedAndRefusedAnswerCommandFacts(t *testing.T) {
	base := pendingQuestionInput()
	answered := *base.State
	answered.Questions = append([]QuestionRecord(nil), base.State.Questions...)
	answered.Questions[0].Answer = &AnswerRecord{QuestionID: "q-1", OptionID: "a"}
	answered.WaitingQuestion = ""
	inAnswered := pendingQuestionInput()
	inAnswered.State = &answered

	for _, tt := range []struct {
		name     string
		in       Input
		body     string
		question string
		option   string
		valid    bool
		problem  string
	}{
		{name: "malformed", in: pendingQuestionInput(), body: "/answer q-1", valid: false, problem: "expected /answer"},
		{name: "unknown option", in: pendingQuestionInput(), body: "/answer q-1 z", question: "q-1", option: "z", valid: true},
		{name: "already answered", in: inAnswered, body: "/answer q-1 b", question: "q-1", option: "b", valid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := &captureRecorder{}
			decisions := &recordingDecisions{}
			card := newCardBoard()
			acts := &Activities{
				Creator: &fakeCreator{}, Deliveries: recorder, Decisions: decisions,
				Boards: boardFor(card),
			}
			deliveryID := "d-" + strings.ReplaceAll(tt.name, " ", "-")
			_ = runQueryCard(t, tt.in, []CardEvent{commentEvent(deliveryID, tt.body)}, acts)
			if len(recorder.intakes) != 1 {
				t.Fatalf("intakes = %+v, want one", recorder.intakes)
			}
			facts := recorder.intakes[0].Command
			if facts == nil || facts.Kind != "answer" || facts.QuestionID != tt.question ||
				facts.OptionID != tt.option || facts.CommentID != "comment-1" ||
				facts.Repository != "agentarchdev/agentarch" || facts.Valid != tt.valid {
				t.Fatalf("intake command facts = %+v, want question %q option %q valid %v",
					facts, tt.question, tt.option, tt.valid)
			}
			if tt.problem == "" && facts.Problem != "" {
				t.Fatalf("intake problem = %q, want empty", facts.Problem)
			}
			if tt.problem != "" && !strings.Contains(facts.Problem, tt.problem) {
				t.Fatalf("intake problem = %q, want %q", facts.Problem, tt.problem)
			}
			outcome := outcomeCommandFacts(t, decisions, deliveryID)
			if outcome.Kind != "answer" || outcome.QuestionID != tt.question ||
				outcome.OptionID != tt.option || outcome.Valid != tt.valid {
				t.Fatalf("intake_resolved command facts = %+v, want same facts", outcome)
			}
			if strings.Contains(strings.Join(decisions.ids(), " "), "answer:") {
				t.Fatalf("decisions = %v, want no answer_recorded for a refused command", decisions.ids())
			}
			if len(card.posted()) != 1 {
				t.Fatalf("comments = %v, want one refusal", card.posted())
			}
		})
	}
}

func TestIntakeCommandFactsAreBounded(t *testing.T) {
	unsafe := commentEvent("d-unsafe",
		"/answer "+strings.Repeat("q", 120)+" "+strings.Repeat("o", 120)+" "+strings.Repeat("r", 900))
	facts := commandFactsForEvent(unsafe)
	if facts == nil || facts.Valid {
		t.Fatalf("unsafe facts = %+v, want invalid facts", facts)
	}
	if len(facts.QuestionID) > commentcmd.MaxQuestionIDChars ||
		len(facts.OptionID) > commentcmd.MaxOptionIDChars ||
		len(facts.Problem) > maxProblemFactChars {
		t.Fatalf("unsafe facts are not bounded: %+v", facts)
	}
	longReason := commandFactsForEvent(commentEvent("d-long-reason",
		"/answer q-1 a "+strings.Repeat("r", 900)))
	if longReason == nil || !longReason.Valid || len(longReason.Reason) > commentcmd.MaxReasonChars {
		t.Fatalf("long reason facts = %+v, want valid bounded reason", longReason)
	}
}

func pendingQuestionInput() Input {
	in := memberInput()
	in.State = &CardState{
		Card: in.Card, ClaimID: in.Card.Key(), Stage: "", ClaimPatch: 1,
		Questions: []QuestionRecord{{
			ID: "q-1", Prompt: "Which?", AllowOther: true,
			Options: []leaderturn.Option{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}},
			AskedBy: "leader", AskedTurn: 1,
		}},
		WaitingQuestion: "q-1",
	}
	return in
}

func TestClaimRequesterCarriesResolvedPrincipal(t *testing.T) {
	claims := &scriptedClaims{}
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &captureRecorder{},
		Boards: boardFor(&fakeBoard{}), Claims: claims,
	}
	ev := event("d1", "development")
	ev.Actor = "ALICE"
	ev.ActorType = "user"
	_ = runQueryCard(t, memberInput(), []CardEvent{ev}, acts)
	if len(claims.requesters) == 0 {
		t.Fatal("Acquire acquired no requester")
	}
	requester := claims.requesters[0]
	if requester.Kind != principal.KindMember || requester.ID != "alice" ||
		requester.Resolution != principal.ResolutionMemberLogin {
		t.Fatalf("requester = %+v", requester)
	}
}

func TestCarryKeepsPrincipalQuestionsAndAnswers(t *testing.T) {
	in := leaderInput()
	state := newState(in)
	state.RequestedBy = principal.Principal{Kind: principal.KindMember, ID: "alice", Resolution: principal.ResolutionMemberLogin}
	state.WaitingQuestion = "q-2"
	state.Questions = []QuestionRecord{
		{ID: "q-1", Prompt: "one", Options: []leaderturn.Option{{ID: "a", Label: "A"}},
			Answer: &AnswerRecord{QuestionID: "q-1", OptionID: "a", Reason: "because", Principal: state.RequestedBy}},
		{ID: "q-2", Prompt: "two", Options: []leaderturn.Option{{ID: "a", Label: "A"}}},
	}
	next := carryInput(in, state)
	if next.State == nil {
		t.Fatal("carryInput left no state")
	}
	if next.State.RequestedBy.ID != "alice" || next.State.WaitingQuestion != "q-2" {
		t.Fatalf("carried state = %+v", next.State)
	}
	if len(next.State.Questions) != 2 || next.State.Questions[0].Answer == nil ||
		next.State.Questions[0].Answer.Reason != "because" {
		t.Fatalf("carried questions = %+v", next.State.Questions)
	}
}

func commentEvent(deliveryID, body string) CardEvent {
	return CardEvent{
		DeliveryID:  deliveryID,
		Kind:        EventIssueComment,
		Event:       "issue_comment",
		Action:      "created",
		Actor:       "bob",
		ActorType:   "User",
		IssueNodeID: "I_1",
		Repository:  "agentarchdev/agentarch",
		CommentID:   "comment-1",
		CommentBody: body,
		OccurredAt:  time.Now().UTC(),
	}
}

func TestCommentRefusalPostsOnceAndLeavesColumnAndGateAlone(t *testing.T) {
	card := newCardBoard()
	decisions := &recordingDecisions{}
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{},
		Boards: boardFor(card), Decisions: decisions,
	}
	ev := commentEvent("d-comment", "/answer q-1 a because")
	state := runQueryCard(t, memberInput(), []CardEvent{ev, ev}, acts)
	if state.Stage != "" || state.Gate != nil || state.Attempt != 0 {
		t.Fatalf("state changed by comment = %+v", state)
	}
	posted := card.posted()
	if len(posted) != 1 {
		t.Fatalf("posted %d comments, want one refusal", len(posted))
	}
	if !strings.Contains(posted[0], "no pending question") {
		t.Fatalf("refusal = %q, want no pending question", posted[0])
	}
	if strings.Contains(strings.Join(decisions.ids(), " "), "answer_recorded") {
		t.Fatalf("decisions = %v, want no answer", decisions.ids())
	}
}

func askDecisionJSON() string {
	return `{"kind":"ask","reason":"need a choice","question":{"prompt":"Which option?","options":[{"id":"a","label":"Option A"},{"id":"b","label":"Option B"}]}}`
}

func TestLeaderAskParksWithoutRunAndAnswerResumes(t *testing.T) {
	card := newCardBoard()
	keys := &leaderKeys{spend: 0.001}
	acts := leaderActivitiesQueue(t, card, keys, "", askDecisionJSON(), validPlanJSON())
	claims := &scriptedClaims{}
	acts.Claims = claims
	decisions := &recordingDecisions{}
	acts.Decisions = decisions
	in := leaderInput()
	in.Members = memberInput().Members

	askState := runQueryCard(t, in, []CardEvent{event("d1", "intake")}, acts)
	if askState.WaitingQuestion != "q-1" || len(askState.Questions) != 1 || askState.Questions[0].Answer != nil {
		t.Fatalf("ask state = %+v", askState)
	}
	if askState.Gate != nil || askState.Plan != nil {
		t.Fatalf("ask touched plan/gate = %+v", askState)
	}
	if len(askState.Turns) != 1 || askState.Turns[0].Outcome != TurnAsked || askState.Turns[0].QuestionID != "q-1" {
		t.Fatalf("ask turns = %+v", askState.Turns)
	}
	if acts.Creator.(*fakeCreator).count() != 0 {
		t.Fatal("ask started a run")
	}
	posted := card.posted()
	if len(posted) != 1 || !strings.Contains(posted[0], "Which option?") ||
		!strings.Contains(posted[0], "`a`") || !strings.Contains(posted[0], "/answer q-1") {
		t.Fatalf("question comments = %v", posted)
	}
	if claims.releases == 0 {
		t.Fatal("ask did not release the claim at rest")
	}
	if ids := decisions.ids(); len(ids) == 0 || !strings.HasPrefix(ids[len(ids)-1], "question:") {
		t.Fatalf("decisions = %v, want a question_asked entry", ids)
	}

	// A signed answer resumes the same stage with the answer and reason in
	// the next turn's brief and metadata.
	resumeCard := newCardBoard()
	resumeKeys := &leaderKeys{spend: 0.001}
	resumeActs := leaderActivitiesQueue(t, resumeCard, resumeKeys, "", askDecisionJSON(), validPlanJSON())
	resumeClaims := &scriptedClaims{}
	resumeActs.Claims = resumeClaims
	resumeDecisions := &recordingDecisions{}
	resumeActs.Decisions = resumeDecisions
	resumed := runQueryCard(t, in, []CardEvent{
		event("d1", "intake"),
		commentEvent("d2", "/answer q-1 b because it is safer"),
	}, resumeActs)
	if resumed.WaitingQuestion != "" {
		t.Fatalf("WaitingQuestion = %q, want cleared", resumed.WaitingQuestion)
	}
	if len(resumed.Questions) != 1 || resumed.Questions[0].Answer == nil {
		t.Fatalf("questions = %+v, want an answer", resumed.Questions)
	}
	answer := resumed.Questions[0].Answer
	if answer.OptionID != "b" || answer.Reason != "because it is safer" ||
		answer.Principal.Kind != principal.KindMember || answer.Principal.ID != "bob" {
		t.Fatalf("answer = %+v", answer)
	}
	if resumed.Plan == nil || len(resumed.Turns) != 2 || resumed.Turns[1].Outcome != TurnApplied {
		t.Fatalf("resumed turns = %+v, plan = %+v", resumed.Turns, resumed.Plan)
	}
	if len(resumeKeys.requests) < 2 || resumeKeys.requests[1].Metadata["prior_answers"] != "1" {
		t.Fatalf("second turn metadata = %+v, want prior_answers=1", resumeKeys.requests)
	}
	comments := resumeCard.posted()
	if len(comments) < 2 {
		t.Fatalf("comments = %v, want question and confirmation", comments)
	}
	var confirm string
	for _, comment := range comments {
		if strings.Contains(comment, "Recorded answer") {
			confirm = comment
		}
	}
	if !strings.Contains(confirm, "Option B") || !strings.Contains(confirm, "because it is safer") ||
		!strings.Contains(confirm, "bob") {
		t.Fatalf("confirmation = %q, want option, reason and member", confirm)
	}
	if resumed.Gate != nil {
		t.Fatalf("answer set gate = %+v", resumed.Gate)
	}
	ids := strings.Join(resumeDecisions.ids(), " ")
	if !strings.Contains(ids, "question:") || !strings.Contains(ids, "answer:") {
		t.Fatalf("decisions = %v, want question and answer entries", resumeDecisions.ids())
	}
}

func TestAnswerRefusalsDoNotRecordAnswerOrSecondComment(t *testing.T) {
	in := leaderInput()
	base := newState(in)
	base.Questions = []QuestionRecord{{
		ID: "q-1", Prompt: "Which?", Options: []leaderturn.Option{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}},
		AskedBy: "leader", AskedTurn: 1,
	}}
	base.WaitingQuestion = "q-1"
	base.Stage = "intake"

	for _, tt := range []struct {
		name string
		body string
		want string
	}{
		{name: "unknown option", body: "/answer q-1 z", want: "no option"},
		{name: "unknown question", body: "/answer q-9 a", want: "no pending question"},
		{name: "malformed", body: "/answer q-1", want: "malformed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			card := newCardBoard()
			decisions := &recordingDecisions{}
			acts := &Activities{
				Creator: &fakeCreator{}, Deliveries: &fakeRecorder{},
				Boards: boardFor(card), Decisions: decisions,
			}
			inCopy := in
			stateCopy := base
			inCopy.State = &stateCopy
			ev := commentEvent("d-refuse", tt.body)
			state := runQueryCard(t, inCopy, []CardEvent{ev}, acts)
			if state.Questions[0].Answer != nil || state.WaitingQuestion != "q-1" {
				t.Fatalf("refusal changed question = %+v", state.Questions[0])
			}
			if len(card.posted()) != 1 || !strings.Contains(card.posted()[0], tt.want) {
				t.Fatalf("comments = %v, want one naming %q", card.posted(), tt.want)
			}
			if strings.Contains(strings.Join(decisions.ids(), " "), "answer_recorded") {
				t.Fatalf("decisions = %v, want no answer_recorded", decisions.ids())
			}
		})
	}

	// Once answered, a second distinct delivery gets a refusal and does not
	// change the recorded answer.
	answered := base
	answered.Questions = append([]QuestionRecord(nil), base.Questions...)
	answered.Questions[0].Answer = &AnswerRecord{
		QuestionID: "q-1", OptionID: "a", Principal: principal.Principal{Kind: principal.KindMember, ID: "alice"},
	}
	answered.WaitingQuestion = ""
	card := newCardBoard()
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{},
		Boards: boardFor(card), Decisions: &recordingDecisions{},
	}
	inAnswered := in
	inAnswered.State = &answered
	state := runQueryCard(t, inAnswered, []CardEvent{commentEvent("d-again", "/answer q-1 b")}, acts)
	if state.Questions[0].Answer.OptionID != "a" {
		t.Fatalf("second answer changed answer = %+v", state.Questions[0].Answer)
	}
	if len(card.posted()) != 1 || !strings.Contains(card.posted()[0], "already answered") {
		t.Fatalf("comments = %v, want already answered", card.posted())
	}
}

func TestAnswerOtherRequiresReasonAndAcceptsWithOne(t *testing.T) {
	question := leaderturn.Question{
		ID: "q-1", Prompt: "Which?", AllowOther: true,
		Options: []leaderturn.Option{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}},
	}
	if wording := renderQuestionComment(question); !strings.Contains(wording, "/answer q-1 other <reason>") {
		t.Fatalf("question comment = %q, want the explicit other command", wording)
	}

	in := leaderInput()
	in.State = &CardState{
		Card: in.Card, ClaimID: in.Card.Key(), Stage: "", ClaimPatch: 1,
		Questions: []QuestionRecord{{
			ID: "q-1", Prompt: "Which?", AllowOther: true,
			Options: []leaderturn.Option{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}},
			AskedBy: "leader", AskedTurn: 1,
		}},
		WaitingQuestion: "q-1",
	}
	card := newCardBoard()
	decisions := &recordingDecisions{}
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{},
		Boards: boardFor(card), Decisions: decisions,
	}
	state := runQueryCard(t, in, []CardEvent{commentEvent("d-no-reason", "/answer q-1 other")}, acts)
	if state.Questions[0].Answer != nil || state.WaitingQuestion != "q-1" {
		t.Fatalf("other without reason changed question = %+v", state.Questions[0])
	}
	if len(card.posted()) != 1 || !strings.Contains(card.posted()[0], "requires a reason") {
		t.Fatalf("comments = %v, want a required reason refusal", card.posted())
	}
	if strings.Contains(strings.Join(decisions.ids(), " "), "answer_recorded") {
		t.Fatalf("decisions = %v, want no answer_recorded", decisions.ids())
	}

	card = newCardBoard()
	decisions = &recordingDecisions{}
	acts = &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{},
		Boards: boardFor(card), Decisions: decisions,
	}
	state = runQueryCard(t, in, []CardEvent{commentEvent("d-other", "/answer q-1 other because it is safer")}, acts)
	answer := state.Questions[0].Answer
	if answer == nil || answer.OptionID != "other" || answer.Reason != "because it is safer" {
		t.Fatalf("answer = %+v, want other with reason", answer)
	}
	if state.WaitingQuestion != "" {
		t.Fatalf("WaitingQuestion = %q, want cleared", state.WaitingQuestion)
	}
	if !strings.Contains(strings.Join(decisions.ids(), " "), "answer:") {
		t.Fatalf("decisions = %v, want an answer decision", decisions.ids())
	}
}

func TestChargeOtherOptionNotAllowedWhenDisabled(t *testing.T) {
	in := leaderInput()
	in.State = &CardState{
		Card: in.Card, ClaimID: in.Card.Key(), ClaimPatch: 1,
		Questions: []QuestionRecord{{
			ID: "q-1", Prompt: "Which?", AllowOther: false,
			Options: []leaderturn.Option{{ID: "a", Label: "A"}},
			AskedBy: "leader", AskedTurn: 1,
		}},
		WaitingQuestion: "q-1",
	}
	card := newCardBoard()
	acts := &Activities{
		Creator: &fakeCreator{}, Deliveries: &fakeRecorder{},
		Boards: boardFor(card), Decisions: &recordingDecisions{},
	}
	state := runQueryCard(t, in, []CardEvent{commentEvent("d-other-off", "/answer q-1 other because")}, acts)
	if state.Questions[0].Answer != nil {
		t.Fatalf("answer = %+v, want none when other is not allowed", state.Questions[0].Answer)
	}
	if len(card.posted()) != 1 || !strings.Contains(card.posted()[0], "has no option") {
		t.Fatalf("comments = %v, want an unknown option refusal", card.posted())
	}
}

func TestChildMaterializationLinksIssueNodesOnParentClaim(t *testing.T) {
	card := newChildBoard()
	projection := &fakeRuns{}
	decision := planJSON(t,
		leaderturn.Task{Key: "impl", Title: "Implement it", Role: "writer", BudgetUSD: 0.1},
		leaderturn.Task{Key: "review", Title: "Review it", Role: "reviewer", BudgetUSD: 0.1},
	)
	acts, _, _ := childActivities(t, card, projection, decision)
	claims := &scriptedClaims{}
	acts.Claims = claims
	_ = runQueryCardUntil(t, childrenInput(4, 1), []CardEvent{event("d1", "intake")}, acts,
		20*time.Second, 25*time.Second)
	if len(claims.issueLinks) != 2 {
		t.Fatalf("issue links = %v, want both child issues mapped on the parent claim", claims.issueLinks)
	}
	seen := map[string]bool{}
	for _, id := range claims.issueLinks {
		seen[id] = true
	}
	for _, want := range []string{"I_1", "I_2"} {
		if !seen[want] {
			t.Fatalf("issue links = %v, want child issue %s", claims.issueLinks, want)
		}
	}
}

func TestGateMoveDoesNotAnswerPendingQuestion(t *testing.T) {
	in := memberInput()
	state := newState(in)
	state.Questions = []QuestionRecord{{ID: "q-1", Prompt: "Which?", Options: []leaderturn.Option{{ID: "a", Label: "A"}}}}
	state.WaitingQuestion = "q-1"
	state.Stage = "intake"
	in.State = &state
	creator := &fakeCreator{}
	acts := &Activities{Creator: creator, Deliveries: &fakeRecorder{}, Boards: boardFor(&fakeBoard{}), Claims: &scriptedClaims{}}
	got := runQueryCard(t, in, []CardEvent{event("d-move", "development")}, acts)
	if got.WaitingQuestion != "q-1" || got.Questions[0].Answer != nil {
		t.Fatalf("gate move touched question = %+v", got)
	}
}

func TestFenceRefusesQuestionCommentConfirmationAndAnswerLedger(t *testing.T) {
	// Question comment: stale claim token fails the comment activity.
	card := newCardBoard()
	keys := &leaderKeys{spend: 0.001}
	acts := leaderActivitiesQueue(t, card, keys, "", askDecisionJSON())
	claims := &scriptedClaims{stale: true}
	acts.Claims = claims
	err := run(t, leaderInput(), []CardEvent{event("d1", "intake")}, acts)
	if err == nil || !strings.Contains(err.Error(), "ClaimStale") {
		t.Fatalf("ask with stale claim error = %v, want ClaimStale", err)
	}

	// Confirmation comment: stale token fails the comment.
	in := leaderInput()
	base := newState(in)
	base.Stage = "intake"
	base.Lease = &ClaimLease{ClaimID: base.ClaimID, FencingToken: 7, ExpiresAt: time.Now().Add(time.Hour)}
	base.Questions = []QuestionRecord{{ID: "q-1", Prompt: "Which?", Options: []leaderturn.Option{{ID: "a", Label: "A"}}}}
	base.WaitingQuestion = "q-1"
	card2 := newCardBoard()
	acts2 := leaderActivitiesQueue(t, card2, &leaderKeys{spend: 0.001}, "", validPlanJSON())
	acts2.Claims = &scriptedClaims{stale: true, now: time.Now().UTC()}
	base.ClaimPatch = 0
	in.State = &base
	err = run(t, in, []CardEvent{commentEvent("d-answer", "/answer q-1 a")}, acts2)
	if err == nil || !strings.Contains(err.Error(), "ClaimStale") {
		t.Fatalf("confirmation with stale claim error = %v, want ClaimStale", err)
	}

	// Ledger append: stale token fails the ledger activity before the comment.
	base2 := newState(in)
	base2.Stage = "intake"
	base2.ClaimPatch = 1
	base2.Lease = &ClaimLease{ClaimID: base2.ClaimID, FencingToken: 7, ExpiresAt: time.Now().Add(time.Hour)}
	base2.Questions = []QuestionRecord{{ID: "q-1", Prompt: "Which?", Options: []leaderturn.Option{{ID: "a", Label: "A"}}}}
	base2.WaitingQuestion = "q-1"
	card3 := newCardBoard()
	acts3 := leaderActivitiesQueue(t, card3, &leaderKeys{spend: 0.001}, "", validPlanJSON())
	acts3.Claims = &scriptedClaims{stale: true, now: time.Now().UTC()}
	acts3.Decisions = &recordingDecisions{}
	in3 := in
	in3.State = &base2
	err = run(t, in3, []CardEvent{commentEvent("d-answer-ledger", "/answer q-1 a")}, acts3)
	if err == nil || !strings.Contains(err.Error(), "ClaimStale") {
		t.Fatalf("answer ledger with stale claim error = %v, want ClaimStale", err)
	}
}
