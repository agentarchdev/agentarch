// Package cardworkflow owns one card for its whole life.
//
// The claim is the workflow itself: the workflow id is derived from the card,
// so a second event signals the running execution instead of starting a second
// one. The workflow decides what a column means, starts at most one run per
// stage, and mirrors what it did back to the card. It holds no credential and
// performs no side effect directly; activities do that.
package cardworkflow

import (
	"sort"
	"time"

	"github.com/agentarchdev/agentarch/internal/cardref"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/leaderturn"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// Signal names.
const (
	// SignalCardEvent delivers one verified board event.
	SignalCardEvent = "card-event"
	// QueryCard returns the card's state.
	QueryCard = "card"
)

// Event kinds. A kind says why the event exists; the stage machine only reads
// the column.
const (
	// EventColumnChanged is a person or automation moving the card.
	EventColumnChanged = "column_changed"
	// EventReconcile is a periodic read that repairs a missed delivery.
	EventReconcile = "reconcile"
	// EventIssueComment is a signed issue comment command delivery.
	EventIssueComment = "issue_comment"
	// EventPRFeedback is a verified pull-request check failure or human
	// changes-requested review for a linked coding run. It never moves the card.
	EventPRFeedback = "pr_feedback"
	// EventPRMerged is a linked pull request merged while the task is live. It
	// fails the card with reason "PR was merged" and starts no new run.
	EventPRMerged = "pr_merged"
	// EventSpecialistResult is a specialist workflow publishing a stored
	// result for this card. It never moves the card or changes its gate.
	EventSpecialistResult = "specialist_result"
	// EventPull is the optional backlog puller selecting a card in a
	// configured non-human column. It carries a system principal, never an
	// approval.
	EventPull = "backlog_pull"
	// EventIntake creates or wakes a card from issue, signed signal, or revert
	// fix-card intake in a configured non-human column.
	EventIntake = "intake"
)

// CardRef names one card and derives its claim.
type CardRef struct {
	Workspace string
	Project   string
	Item      string
}

// Key is the deterministic workflow id and the claim id. It delegates to the
// shared cardref package so every package derives the key the same way.
func (c CardRef) Key() string {
	return c.Ref().Key()
}

// Ref returns the shared reference for this card.
func (c CardRef) Ref() cardref.Ref {
	return cardref.Ref{Workspace: c.Workspace, Project: c.Project, Item: c.Item}
}

// Column is one resolved column policy: the provider's option id, resolved on
// the first event, plus the stage the squad assigns to it. Storing the option
// id rather than the display name makes a rename harmless.
type Column struct {
	OptionID string
	Stage    factory.SquadStage
}

// Input starts a card workflow. The squad and its columns are pinned here, so
// a configuration publish during the card's life cannot change its policy.
type Input struct {
	Card          CardRef
	PolicyVersion string
	Squad         factory.Squad
	Columns       map[string]Column
	Generation    int
	// FailureColumn is the workspace's board failure column, pinned with the
	// squad. A stage's own on_failure wins; this is the fallback the run's
	// handoff also uses, so a card that classifies a failed move reads the same
	// column the run landed on.
	FailureColumn string
	// SuccessColumn is the workspace's board success column, the fallback when
	// a stage declares no on_success.
	SuccessColumn string
	// Leader is the pinned leader agent a leader stage calls. It comes from the
	// same snapshot as the squad, so the model that plans a card cannot change
	// under it.
	Leader LeaderSpec `json:"leader,omitempty"`
	// Lessons is the pinned snapshot's validated lessons. It travels with the
	// card so leader turns select from the same snapshot the card started on.
	Lessons []lesson.Lesson `json:"lessons,omitempty"`
	// Policy is the pinned workspace run policy, used to drop lesson text that
	// contradicts the current bounds.
	Policy *factory.Policy `json:"policy,omitempty"`
	// Members is the workspace's optional people directory from the pinned
	// snapshot. The hook resolves the sender through its route entry; the card
	// keeps it so an event that arrives without a resolved principal can still
	// be attributed to the same snapshot.
	Members factory.MemberDirectory `json:"members,omitempty"`
	// RequiredChecks are the workspace's declared required GitHub check names
	// pinned with the squad for review-gate evidence.
	RequiredChecks []string `json:"required_checks,omitempty"`
	// Workflows are the specialist workflow definitions pinned with the
	// workspace snapshot. Advisory triggers start these definitions as-is.
	Workflows map[string]factory.Workflow `json:"workflows,omitempty"`
	// State carries the bounded ledger across a ContinueAsNew handoff. The
	// starter leaves it nil; only the workflow fills it in.
	State *CardState `json:"state,omitempty"`
}

// LeaderSpec is one pinned leader agent: who answers, with which model, and
// with which workspace prompt.
type LeaderSpec struct {
	Agent        string `json:"agent,omitempty"`
	Model        string `json:"model,omitempty"`
	Instructions string `json:"instructions,omitempty"`
}

// CardEvent is one verified board event, already typed. A provider payload is
// decoded into this before it reaches the workflow.
type CardEvent struct {
	DeliveryID string `json:"delivery_id"`
	Kind       string `json:"kind"`
	From       string `json:"from,omitempty"`
	To         string `json:"to,omitempty"`
	Actor      string `json:"actor,omitempty"`
	// ActorType is what the provider says the sender is: User, Bot, or
	// Organization. A gate needs it, because a login alone cannot tell a
	// person from a GitHub App's bot user, and a bot that can cross a gate by
	// default is not a gate.
	ActorType  string    `json:"actor_type,omitempty"`
	OccurredAt time.Time `json:"occurred_at"`
	// ActorID and ActorNodeID preserve the provider sender identity for the
	// principal resolver and claim requester record.
	ActorID     string `json:"actor_id,omitempty"`
	ActorNodeID string `json:"actor_node_id,omitempty"`
	// ContentNodeID is the issue node behind the card, preserved from the
	// projects payload for the durable issue-node mapping.
	ContentNodeID string `json:"content_node_id,omitempty"`
	// Event and Action name the provider event and its action, and
	// PayloadDigest is the SHA-256 of the signed body the intake record keeps.
	Event         string `json:"event,omitempty"`
	Action        string `json:"action,omitempty"`
	PayloadDigest string `json:"payload_digest,omitempty"`
	// Principal is the sender resolved through the workspace's member
	// directory when the event was decoded. It is pinned with the event so a
	// later publish cannot rewrite who acted.
	Principal principal.Principal `json:"principal,omitzero"`
	// Issue comment fields. They are only set on EventIssueComment.
	IssueNodeID string `json:"issue_node_id,omitempty"`
	Repository  string `json:"repository,omitempty"`
	CommentID   string `json:"comment_id,omitempty"`
	CommentBody string `json:"comment_body,omitempty"`
	// PRFeedback carries bounded pull-request feedback facts. It is set on
	// EventPRFeedback and carries the merged pull request on EventPRMerged.
	PRFeedback *runs.PRFeedback `json:"pr_feedback,omitempty"`
	// Reconcile carries the terminal stage-run facts the card reconciler
	// observed. It is set only on EventReconcile.
	Reconcile *ReconcileFacts `json:"reconcile,omitempty"`
	// Specialist carries the bounded result identity a specialist workflow
	// published. It is set only on EventSpecialistResult.
	Specialist *SpecialistEvent `json:"specialist,omitempty"`
}

// SpecialistStagePending is one blocking workflow stage waiting for all bound
// workflows' results before the card moves.
type SpecialistStagePending struct {
	Column    string                            `json:"column"`
	Attempt   int                               `json:"attempt"`
	Key       string                            `json:"key"`
	Workflows []string                          `json:"workflows"`
	Results   map[string]SpecialistStageOutcome `json:"results,omitempty"`
}

// SpecialistStageOutcome is one bound workflow's recorded result for a
// blocking stage.
type SpecialistStageOutcome struct {
	Status   string `json:"status"`
	ResultID string `json:"result_id,omitempty"`
}

// SpecialistEvent names one stored specialist workflow result.
type SpecialistEvent struct {
	ResultID        string `json:"result_id"`
	Workflow        string `json:"workflow"`
	WorkflowVersion string `json:"workflow_version,omitempty"`
	Status          string `json:"status,omitempty"`
	Trigger         string `json:"trigger,omitempty"`
	TriggerKey      string `json:"trigger_key,omitempty"`
}

// ReconcileFacts names the terminal stage run a periodic reconciler observed
// when the board delivery never arrived.
type ReconcileFacts struct {
	RunID   string `json:"run_id"`
	Status  string `json:"status"`
	Stage   string `json:"stage"`
	Attempt int    `json:"attempt"`
}

// CardFailure records a terminal failure the platform applied without a run:
// currently a merged pull request. A person moving the card out of the failed
// column clears it so the card can be reworked again.
type CardFailure struct {
	Reason         string    `json:"reason"`
	Column         string    `json:"column,omitempty"`
	PullRequestKey string    `json:"pull_request_key,omitempty"`
	PullRequestURL string    `json:"pull_request_url,omitempty"`
	Marker         string    `json:"marker,omitempty"`
	OccurredAt     time.Time `json:"occurred_at"`
}

// ClaimLease is the card workflow's carried claim lease.
type ClaimLease struct {
	ClaimID      string    `json:"claim_id,omitempty"`
	FencingToken int64     `json:"fencing_token,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
}

// CardState is the bounded ledger a turn reads and the query returns.
type CardState struct {
	Card          CardRef `json:"card"`
	Stage         string  `json:"stage,omitempty"`
	ClaimID       string  `json:"claim_id"`
	PolicyVersion string  `json:"policy_version,omitempty"`
	Generation    int     `json:"generation"`

	// Seen is a bounded list of recent delivery ids. It answers a duplicate
	// while the workflow is live; delivery.Recorder answers one that arrives
	// after it closed.
	Seen []string `json:"seen,omitempty"`
	// Runs maps a stage to the run it started, so a second event in one stage
	// never starts a second run.
	Runs map[string]string `json:"runs,omitempty"`
	// Options maps a column name to the provider's option id, pinned from the
	// board on the first event. It is filled once and never re-resolved, so a
	// rename on the board cannot slide an already-planned card.
	Options map[string]string `json:"options,omitempty"`
	// Notebook is bounded room for the leader's notes. Slice 2 does not write
	// to it; it exists so the shape does not change later.
	Notebook []string `json:"notebook,omitempty"`

	// Plan is the plan the card follows. Workflow state is the record; the
	// card comment is a mirror of it.
	Plan *leaderturn.Plan `json:"plan,omitempty"`
	// PlanVersion counts applied plans. Every mirror comment is marked with
	// it, so a retried activity cannot post one version twice.
	PlanVersion int `json:"plan_version,omitempty"`
	// Turns is the bounded decision log: what each leader turn decided, what
	// it spent, and what the board mirror did with it.
	Turns []TurnRecord `json:"turns,omitempty"`
	// TurnCount is the number of leader turns this card has run. It is
	// monotonic even when the log is pruned, so a turn's number and its key
	// alias stay unique for the card's life.
	TurnCount int `json:"turn_count,omitempty"`
	// LeaderSpendUSD is what leader turns have spent on this card. The spend of
	// a turn that produced nothing is included.
	LeaderSpendUSD float64 `json:"leader_spend_usd,omitempty"`
	// LeaderTurns records the plan version a column's leader turn produced, so
	// a second event in one stage does not run a second turn.
	LeaderTurns map[string]int `json:"leader_turns,omitempty"`
	// Children is what the card did about each plan task: its card, its run,
	// and the budget reservation that run holds. The plan is the intent; this
	// is the record.
	Children []ChildRecord `json:"children,omitempty"`
	// Events counts the steps one execution applied: board events and the poll
	// ticks a live child arms. ContinueAsNew reads it, because both write
	// history.
	Events int `json:"events,omitempty"`
	// ChildSettlement is the settlement rule this card was recorded with: the
	// workflow.GetVersion answer, taken once on the execution the card started
	// with and carried across every handoff. Zero — the field absent — is a
	// history recorded before the change and means the pre-slice settlement;
	// 1 is charge-on-finish. There is no third value.
	ChildSettlement int `json:"child_settlement,omitempty"`
	// GatePatch and ReworkPatch are the slice-4 behavior decisions, taken the
	// same way and at the same time: zero, the field absent, is a card recorded
	// before that change, which keeps the behavior it had for every delivery
	// already in its history. A pre-slice card asks the gate's version question
	// per delivery (see gatedDelivery), so it is gated from its next delivery;
	// every handoff writes GatePatch = 1 into the carried state (see
	// carryInput), and from that execution on the answer is the bit.
	GatePatch   int `json:"gate_patch,omitempty"`
	ReworkPatch int `json:"rework_patch,omitempty"`
	// GateEvidencePatch is the version answer for review-gate evidence on the
	// park comment. Zero is a card recorded before that activity existed.
	GateEvidencePatch int `json:"gate_evidence_patch,omitempty"`
	// LeaderSpendPatch gates recording each leader turn's spend in the
	// decision ledger. Zero is a card recorded before cost accounting existed.
	LeaderSpendPatch int `json:"leader_spend_patch,omitempty"`
	// GateRoutingPatch gates reviewer routing, gate_parked decisions, and the
	// second escalation reminder. Zero keeps the old park comment and one
	// reminder for pre-routing card histories.
	GateRoutingPatch int `json:"gate_routing_patch,omitempty"`
	// GateTimerClaimPatch gates reacquiring the card lease for the reminder and
	// escalation comments after a parked card released it at rest.
	GateTimerClaimPatch int `json:"gate_timer_claim_patch,omitempty"`
	// SpecialistPatch gates advisory specialist workflow triggers and result
	// events. Zero is a card recorded before specialist workflows existed.
	SpecialistPatch int `json:"specialist_patch,omitempty"`
	// SpecialistTriggers records the advisory workflows started for a stage
	// and attempt key so a redelivery does not start them twice.
	SpecialistTriggers map[string]string `json:"specialist_triggers,omitempty"`
	// SpecialistStages records each blocking workflow stage this card started,
	// keyed by stage and attempt, so a rework back into the stage is
	// recognizable and a redelivery does not start it twice.
	SpecialistStages map[string]string `json:"specialist_stages,omitempty"`
	// SpecialistPending is the blocking workflow stage currently waiting for
	// its workflows' results.
	SpecialistPending *SpecialistStagePending `json:"specialist_pending,omitempty"`
	// Attempt is how many times the card has entered its current round of
	// work: 1 for the first, one more for every accepted rework. An old record
	// carries zero and reads as one. Runs, leader turns and child markers are
	// keyed by it, so a rework never collides with the work it replaces.
	Attempt int `json:"attempt,omitempty"`
	// Gate is the human stage the card is parked at, and since when. Nil means
	// the card is not waiting on a person.
	Gate *GateState `json:"gate,omitempty"`
	// Approvals is the bounded log of gate decisions: who let the card
	// through, on which attempt, and with which delivery.
	Approvals []Approval `json:"approvals,omitempty"`
	// Reworks is the bounded log of reworks: what moved the card back, from
	// which stage and to which, and the attempt it started.
	Reworks []ReworkRecord `json:"reworks,omitempty"`
	// ReworkStop records that the card refused a rework because the attempt cap
	// was reached. It is terminal for rework: a card that stopped does not
	// start reworking again, whatever the board does next.
	ReworkStop *ReworkStop `json:"rework_stop,omitempty"`
	// Failure records a platform-applied terminal failure (a merged pull
	// request). The card posts one marked failure comment and moves to the
	// failure column, then starts nothing until a person moves it again.
	Failure *CardFailure `json:"failure,omitempty"`
	// Lease is the durable claim lease this execution holds, carried across a
	// ContinueAsNew handoff.
	Lease *ClaimLease `json:"lease,omitempty"`
	// ClaimPatch is the patchClaim answer, carried like GatePatch so replay
	// follows the branch the card was recorded with.
	ClaimPatch int `json:"claim_patch,omitempty"`
	// PRFeedbackPatch gates the pull-request feedback auto-fix path and is
	// carried across handoffs like the other behavior bits.
	PRFeedbackPatch int `json:"pr_feedback_patch,omitempty"`
	// StartCommentPatch gates the card comment posted when a stage starts a
	// run; old card histories keep replaying without the extra comment.
	StartCommentPatch int `json:"start_comment_patch,omitempty"`
	// PRFixCount is the card's durable count of started automatic PR follow-up
	// runs. It is independent of the human rework attempt cap and caps at
	// MaxPRFixes.
	PRFixCount int `json:"pr_fix_count,omitempty"`
	// PRFeedbackSeen is the bounded durable per-(repo, PR, head SHA) trigger
	// dedupe list for pull-request feedback.
	PRFeedbackSeen []string `json:"pr_feedback_seen,omitempty"`
	// PRFixes logs started and stopped/skipped pull-request follow-ups.
	PRFixes []PRFixRecord `json:"pr_fixes,omitempty"`
	// RequestedBy is the principal that first asked for work on this card. It
	// is pinned when the first delivery is accepted and carried across every
	// handoff, so a later member directory publish cannot rewrite the record.
	RequestedBy principal.Principal `json:"requested_by,omitzero"`
	// Questions is the bounded log of leader questions and their answers.
	// WaitingQuestion names the one unanswered question the card is parked on;
	// it is separate from Gate, and answering it never records an approval.
	Questions       []QuestionRecord `json:"questions,omitempty"`
	WaitingQuestion string           `json:"waiting_question,omitempty"`
}

// PRFixRecord is one automatic pull-request follow-up decision.
type PRFixRecord struct {
	Number            int       `json:"number,omitempty"`
	Key               string    `json:"key,omitempty"`
	Source            string    `json:"source,omitempty"`
	Repository        string    `json:"repository,omitempty"`
	PullRequestNumber int       `json:"pull_request_number,omitempty"`
	HeadSHA           string    `json:"head_sha,omitempty"`
	Branch            string    `json:"branch,omitempty"`
	RunID             string    `json:"run_id,omitempty"`
	Outcome           string    `json:"outcome,omitempty"`
	Reason            string    `json:"reason,omitempty"`
	At                time.Time `json:"at,omitempty"`
}

// QuestionRecord is one leader question as the card carries it.
type QuestionRecord struct {
	ID         string              `json:"id"`
	Prompt     string              `json:"prompt"`
	Options    []leaderturn.Option `json:"options"`
	AllowOther bool                `json:"allow_other,omitempty"`
	AskedBy    string              `json:"asked_by,omitempty"`
	AskedTurn  int                 `json:"asked_turn,omitempty"`
	Answer     *AnswerRecord       `json:"answer,omitempty"`
}

// AnswerRecord is one accepted answer to a leader question.
type AnswerRecord struct {
	QuestionID string              `json:"question_id"`
	OptionID   string              `json:"option_id"`
	Reason     string              `json:"reason,omitempty"`
	Principal  principal.Principal `json:"principal"`
	CommentID  string              `json:"comment_id,omitempty"`
	DeliveryID string              `json:"delivery_id,omitempty"`
	AnsweredAt time.Time           `json:"answered_at"`
}

// GateState is a card parked at a human stage.
type GateState struct {
	Column  string    `json:"column"`
	Attempt int       `json:"attempt"`
	Since   time.Time `json:"since"`
	// DeliveryID is the delivery that parked the card, so a redelivery of it
	// posts no second park comment.
	DeliveryID string `json:"delivery_id,omitempty"`
	// Reminded records that the first reminder went out. A gate reminder never
	// advances the card, so the flag only stops a second first reminder.
	Reminded bool `json:"reminded,omitempty"`
	// Escalated records that the optional second reminder went out.
	Escalated bool `json:"escalated,omitempty"`
	// Assignee, AssigneeSource and AssigneeReason are the advisory reviewer
	// chosen at park time. Empty on a pre-routing card or an unassigned gate;
	// Approvers alone still decides who may approve.
	Assignee       string `json:"assignee,omitempty"`
	AssigneeSource string `json:"assignee_source,omitempty"`
	AssigneeReason string `json:"assignee_reason,omitempty"`
	// Evidence is the bounded evidence summary shown at park time. Nil on a
	// pre-evidence card or one parked without a collection.
	Evidence *GateEvidence `json:"evidence,omitempty"`
}

// Approval is one person letting a card through a gate.
type Approval struct {
	Column     string              `json:"column"`
	Attempt    int                 `json:"attempt"`
	By         string              `json:"by,omitempty"`
	ActorType  string              `json:"actor_type,omitempty"`
	Principal  principal.Principal `json:"principal,omitzero"`
	DeliveryID string              `json:"delivery_id,omitempty"`
	At         time.Time           `json:"at"`
}

// Rework triggers. A failure is the stage's own failure column; a rejection is
// a person moving the card back to a stage this attempt already ran.
const (
	TriggerFailure   = "failure"
	TriggerRejection = "rejection"
)

// ReworkRecord is one rework: the delivery that caused it, where it moved the
// card, and the attempt it started.
type ReworkRecord struct {
	Attempt   int                 `json:"attempt"`
	From      string              `json:"from,omitempty"`
	To        string              `json:"to"`
	Trigger   string              `json:"trigger"`
	RunID     string              `json:"run_id,omitempty"`
	By        string              `json:"by,omitempty"`
	ActorType string              `json:"actor_type,omitempty"`
	Principal principal.Principal `json:"principal,omitzero"`
	At        time.Time           `json:"at"`
}

// ReworkStop is why a card stopped reworking: the attempt it had reached and
// the cap it hit.
type ReworkStop struct {
	Attempt int       `json:"attempt"`
	Cap     int       `json:"cap"`
	Stage   string    `json:"stage,omitempty"`
	Trigger string    `json:"trigger"`
	At      time.Time `json:"at"`
}

// Turn outcomes. A refused decision and a failed model call are both turns the
// card recorded, and both write nothing to the board.
const (
	// TurnApplied is a turn whose plan the platform accepted.
	TurnApplied = "applied"
	// TurnRefused is a turn whose decision failed validation.
	TurnRefused = "refused"
	// TurnFailed is a turn that could not produce a decision.
	TurnFailed = "failed"
	// TurnNoop is a turn that decided there was nothing to do.
	TurnNoop = "noop"
	// TurnAsked is a turn whose ask question the card recorded and posted.
	TurnAsked = "asked"
)

// Mirror outcomes. The plan comment is advisory, so a mirror that could not be
// written is recorded and does not fail the turn.
const (
	// MirrorPosted is a plan rendered on the card.
	MirrorPosted = "posted"
	// MirrorSkippedDraft is a plan left in state because the card is a draft
	// issue, which GitHub cannot comment on.
	MirrorSkippedDraft = "skipped_draft"
	// MirrorSkippedNoBoard is a plan left in state because the workspace has no
	// board adapter to comment with.
	MirrorSkippedNoBoard = "skipped_no_board"
	// MirrorFailed is a comment the board refused or never confirmed.
	MirrorFailed = "failed"
)

// TurnRecord is one leader turn as the card's query returns it. It is the
// record of what the card spent and why it holds the plan it does.
type TurnRecord struct {
	// Version is the card's 1-based turn number.
	Version int    `json:"version"`
	Stage   string `json:"stage"`
	Kind    string `json:"kind,omitempty"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`

	Model      string  `json:"model,omitempty"`
	KeyAlias   string  `json:"key_alias,omitempty"`
	KeyRevoked bool    `json:"key_revoked,omitempty"`
	SpendUSD   float64 `json:"spend_usd,omitempty"`
	SpendKnown bool    `json:"spend_known,omitempty"`
	// SpendSource says where the priced figure came from: the turn key's own
	// total, or the proxy's spend log for the request.
	SpendSource string `json:"spend_source,omitempty"`
	// PromptTokens and CompletionTokens are what the provider reported. They
	// stand in for the priced spend when the proxy has not booked it yet.
	PromptTokens     int                `json:"prompt_tokens,omitempty"`
	CompletionTokens int                `json:"completion_tokens,omitempty"`
	BriefDigest      string             `json:"brief_digest,omitempty"`
	Lessons          []lesson.LessonRef `json:"lessons,omitempty"`
	LessonsDigest    string             `json:"lessons_digest,omitempty"`

	PlanVersion int       `json:"plan_version,omitempty"`
	QuestionID  string    `json:"question_id,omitempty"`
	Mirror      string    `json:"mirror,omitempty"`
	MirrorNote  string    `json:"mirror_note,omitempty"`
	At          time.Time `json:"at"`
}

// Caps on the state a workflow carries. Every growing field has one, because
// the state is what a handoff carries forward.
const (
	// MaxSeenDeliveries bounds the recent-delivery list.
	MaxSeenDeliveries = 32
	// MaxNotebookEntries bounds the leader's notes.
	MaxNotebookEntries = 32
	// MaxTurns bounds the decision log. The log is what makes a card's spend
	// and its refusals readable, and it is carried by ContinueAsNew like every
	// other growing field.
	MaxTurns = 16
	// MaxApprovals and MaxReworks bound the two decision logs. A card's attempt
	// cap is at most MaxAttemptsCeiling, so a bounded log never loses a record
	// a later attempt could read.
	MaxApprovals = 8
	MaxReworks   = 8
	// MaxQuestions bounds the question/answer log carried across handoffs.
	MaxQuestions = 8
	// MaxPRFixes is the per-card cap on automatic pull-request follow-up runs.
	MaxPRFixes = 3
	// MaxPRFeedbackSeen bounds the trigger dedupe list carried across handoffs.
	MaxPRFeedbackSeen = 64
	// MaxPRFixLog bounds the carried auto-fix log.
	MaxPRFixLog = 16
	// ContinueAsNewTrigger is how many events one execution applies before it
	// hands off to a fresh run. It is deliberately conservative: workflow
	// history growth per card event is unmeasured, and experiment 8 tunes this
	// constant. At 100 events a card stays far below Temporal's history
	// ceiling even if each event grows to a dozen history entries.
	ContinueAsNewTrigger = 100
)

func newState(in Input) CardState {
	if in.State != nil {
		// A ContinueAsNew handoff: the claim, the plan and every counter came
		// forward, so the new execution continues the same card instead of
		// starting a second one.
		state := *in.State
		if state.Runs == nil {
			state.Runs = make(map[string]string, len(in.Columns))
		}
		if state.Options == nil {
			state.Options = make(map[string]string, len(in.Columns))
		}
		if state.LeaderTurns == nil {
			state.LeaderTurns = make(map[string]int)
		}
		if state.SpecialistTriggers == nil {
			state.SpecialistTriggers = make(map[string]string)
		}
		if state.SpecialistStages == nil {
			state.SpecialistStages = make(map[string]string)
		}
		if state.ClaimID == "" {
			state.ClaimID = in.Card.Key()
		}
		return state
	}
	return CardState{
		Card:               in.Card,
		ClaimID:            in.Card.Key(),
		PolicyVersion:      in.PolicyVersion,
		Generation:         in.Generation,
		Runs:               make(map[string]string, len(in.Columns)),
		Options:            make(map[string]string, len(in.Columns)),
		LeaderTurns:        make(map[string]int),
		SpecialistTriggers: make(map[string]string),
		SpecialistStages:   make(map[string]string),
	}
}

// appendTurn records one turn and keeps the log bounded. The newest turns are
// the ones a person reading a stuck card needs, so the oldest goes first.
func appendTurn(state *CardState, turn TurnRecord) {
	state.Turns = append(state.Turns, turn)
	if len(state.Turns) > MaxTurns {
		state.Turns = append([]TurnRecord(nil), state.Turns[len(state.Turns)-MaxTurns:]...)
	}
}

// appendQuestion records one question and keeps the log bounded, always
// keeping the currently waiting question.
func appendQuestion(state *CardState, question QuestionRecord) {
	state.Questions = append(state.Questions, question)
	if len(state.Questions) <= MaxQuestions {
		return
	}
	trimmed := make([]QuestionRecord, 0, MaxQuestions)
	extra := len(state.Questions) - MaxQuestions
	for _, existing := range state.Questions {
		if extra > 0 && existing.ID != state.WaitingQuestion {
			extra--
			continue
		}
		trimmed = append(trimmed, existing)
	}
	if len(trimmed) > MaxQuestions {
		trimmed = trimmed[len(trimmed)-MaxQuestions:]
	}
	state.Questions = trimmed
}

// pendingQuestion returns the unanswered question with the given id.
func pendingQuestion(state CardState, id string) (int, bool) {
	for i := range state.Questions {
		if state.Questions[i].ID == id {
			return i, state.Questions[i].Answer == nil
		}
	}
	return 0, false
}

// columns returns the sorted column names the squad configured.
func columns(in Input) []string {
	names := make([]string, 0, len(in.Columns))
	for name := range in.Columns {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// pinned reports whether every configured column already has an option id.
func pinned(state CardState, in Input) bool {
	for name := range in.Columns {
		if state.Options[name] == "" {
			return false
		}
	}
	return true
}

// pin records the option ids resolved on the board.
func pin(state *CardState, resolved map[string]string) {
	if state.Options == nil {
		state.Options = make(map[string]string, len(resolved))
	}
	for name, id := range resolved {
		state.Options[name] = id
	}
}

// seen reports whether the delivery id is in the recent list.
func seen(state CardState, deliveryID string) bool {
	for _, id := range state.Seen {
		if id == deliveryID {
			return true
		}
	}
	return false
}

// remember appends a delivery id and drops the oldest beyond the cap.
func remember(state *CardState, deliveryID string) {
	state.Seen = append(state.Seen, deliveryID)
	if len(state.Seen) > MaxSeenDeliveries {
		state.Seen = append([]string(nil), state.Seen[len(state.Seen)-MaxSeenDeliveries:]...)
	}
}

// memberAgent resolves a roster role to its agent name.
func memberAgent(squad factory.Squad, role string) (string, bool) {
	for _, member := range squad.Members {
		if member.Role == role {
			return member.Agent, true
		}
	}
	return "", false
}
