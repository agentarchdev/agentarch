// Package leaderturn is one leader turn: a bounded brief in, a typed decision
// out, and nothing else.
//
// A turn has no tools (R9). It reads a brief assembled from the card, the plan
// and the roster, calls the model gateway once, and returns a decision the card
// workflow validates before anything is written. The caps in this package are
// part of that contract: the brief is the whole context a leader has, a card
// body is written by whoever can create a card, and the state a decision
// produces is carried by a workflow that may live for days.
package leaderturn

import (
	"log/slog"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/lesson"
)

// Caps on the brief. Every field is cut to its cap before the call, so a large
// card body or a long notebook cannot grow the prompt without a bound.
const (
	// MaxTitleChars bounds a card title in the brief.
	MaxTitleChars = 200
	// MaxBodyChars bounds a card body in the brief.
	MaxBodyChars = 4000
	// MaxInstructionsChars bounds the leader agent's workspace prompt.
	MaxInstructionsChars = 4000
	// MaxSummaryChars bounds a plan summary.
	MaxSummaryChars = 600
	// MaxReasonChars bounds a decision's reason and a recorded failure.
	MaxReasonChars = 800
	// MaxTaskTitleChars bounds one task title.
	MaxTaskTitleChars = 120
	// MaxTaskBodyChars bounds one task body.
	MaxTaskBodyChars = 800
	// MaxTaskAcceptanceChars bounds one task's acceptance statement.
	MaxTaskAcceptanceChars = 400
	// MaxTaskKeyChars bounds a task key, which is also a child marker later.
	MaxTaskKeyChars = 64
	// MaxRoles bounds the roster in the brief.
	MaxRoles = 32
	// MaxDependsOn bounds the dependencies one task may name.
	MaxDependsOn = 8
	// MaxDecisions bounds recent turn outcomes in the brief.
	MaxDecisions = 8
	// MaxNotebookEntries bounds the leader's notes in the brief.
	MaxNotebookEntries = 8
	// MaxBriefedTasks bounds the plan summary in the brief.
	MaxBriefedTasks = 12
	// MaxPlanTasks is the platform's own fan-out ceiling. A workspace may set a
	// tighter max_children; it cannot raise this one.
	MaxPlanTasks = 12
	// MaxPlanDepth is the platform's own dependency-depth ceiling, for the same
	// reason.
	MaxPlanDepth = 4
	// Question and prior-answer bounds. A question is one bounded choice set,
	// and the brief keeps only the recent answers a leader must respect.
	MaxQuestionPromptChars = 400
	MinQuestionOptions     = 2
	MaxQuestionOptions     = 8
	MaxOptionLabelChars    = 120
	MaxOptionDetailChars   = 300
	MaxPriorAnswers        = 8
)

// Charter is the standing context of a card: who owns it and which policy it
// was started with.
type Charter struct {
	Workspace     string `json:"workspace"`
	Stage         string `json:"stage,omitempty"`
	PolicyVersion string `json:"policy_version,omitempty"`
	ClaimID       string `json:"claim_id"`
	Generation    int    `json:"generation"`
}

// Card is the text a plan is made from. Body is untrusted: it is written by
// whoever can create a card.
type Card struct {
	Title  string `json:"title,omitempty"`
	Body   string `json:"body,omitempty"`
	URL    string `json:"url,omitempty"`
	Column string `json:"column,omitempty"`
	Actor  string `json:"actor,omitempty"`
}

// Role is one roster entry the leader may assign work to.
type Role struct {
	Role  string `json:"role"`
	Agent string `json:"agent"`
}

// Limits are the caps a decision is judged against. A zero field means the
// workspace declared no limit; the platform ceiling still applies.
type Limits struct {
	MaxChildren int     `json:"max_children,omitempty"`
	MaxDepth    int     `json:"max_depth,omitempty"`
	BudgetUSD   float64 `json:"budget_usd,omitempty"`
}

// Budget is what a card may still spend, as the turn sees it.
type Budget struct {
	CapUSD       float64 `json:"cap_usd"`
	SpentUSD     float64 `json:"spent_usd"`
	RemainingUSD float64 `json:"remaining_usd"`
}

// PlanBrief is the plan the leader proposed last time, reduced to what the next
// turn needs to avoid repeating itself.
type PlanBrief struct {
	Version int         `json:"version"`
	Summary string      `json:"summary,omitempty"`
	Tasks   []TaskBrief `json:"tasks,omitempty"`
}

// TaskBrief is one row of the current plan in the brief.
type TaskBrief struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Role   string `json:"role"`
	Depth  int    `json:"depth,omitempty"`
	Status string `json:"status,omitempty"`
}

// BriefLesson is one selected lesson as the leader sees it: the traceability
// reference and the bounded advisory text. It is user-message context, never
// part of the system prompt or the trusted instructions.
type BriefLesson struct {
	ID         string `json:"id"`
	Digest     string `json:"digest"`
	SourceURL  string `json:"source_url"`
	RunID      string `json:"run_id,omitempty"`
	ReviewID   string `json:"review_id,omitempty"`
	ReviewedBy string `json:"reviewed_by,omitempty"`
	Text       string `json:"text"`
}

// Ref returns the traceability reference carried by the brief lesson.
func (l BriefLesson) Ref() lesson.LessonRef {
	return lesson.LessonRef{
		ID:         l.ID,
		Digest:     l.Digest,
		SourceURL:  l.SourceURL,
		RunID:      l.RunID,
		ReviewID:   l.ReviewID,
		ReviewedBy: l.ReviewedBy,
	}
}

// PriorAnswer is one answered leader question as the next turn reads it: the
// question, the chosen option, the reason and who answered. It is bounded so a
// long answer cannot grow the brief.
type PriorAnswer struct {
	QuestionID  string `json:"question_id"`
	Prompt      string `json:"prompt,omitempty"`
	OptionID    string `json:"option_id"`
	OptionLabel string `json:"option_label,omitempty"`
	Reason      string `json:"reason,omitempty"`
	Actor       string `json:"actor,omitempty"`
}

// Brief is the whole context of one leader turn. It is a value: the turn builds
// it, sends it, and keeps nothing.
type Brief struct {
	Charter      Charter       `json:"charter"`
	Card         Card          `json:"card"`
	Plan         *PlanBrief    `json:"plan,omitempty"`
	Roster       []Role        `json:"roster,omitempty"`
	Limits       Limits        `json:"limits"`
	Budget       Budget        `json:"budget"`
	Decisions    []string      `json:"decisions,omitempty"`
	Notebook     []string      `json:"notebook,omitempty"`
	Lessons      []BriefLesson `json:"lessons,omitempty"`
	PriorAnswers []PriorAnswer `json:"prior_answers,omitempty"`
}

// BriefInput is what the workflow's ledger and one card read supply.
type BriefInput struct {
	Charter   Charter
	Card      Card
	Plan      *Plan
	Roster    []Role
	Limits    Limits
	Budget    Budget
	Decisions []string
	Notebook  []string
	// PriorAnswers are the card's answered questions, oldest first.
	PriorAnswers []PriorAnswer
	// Lessons is the pinned snapshot's lesson list. NewBrief selects the
	// eligible ones for Role, Stage, Policy and Now.
	Lessons []lesson.Lesson
	// Role is the role the turn serves; empty means the built-in leader role.
	Role string
	// Stage is the stage the turn serves, such as a configured column.
	Stage string
	// Now is the selection clock. Zero falls back to the current UTC time.
	Now time.Time
	// Policy carries the workspace bounds lesson texts are checked against.
	Policy lesson.Policy
	// Logger receives one line per dropped lesson for this brief. Nil is quiet.
	Logger *slog.Logger
}

// NewBrief assembles a brief, cutting every field that came from a person or a
// model to its cap. It never fails: a brief over a cap is a shortened brief,
// because refusing to turn on a long card would make the card unplannable.
func NewBrief(in BriefInput) Brief {
	brief := Brief{
		Charter: Charter{
			Workspace:     in.Charter.Workspace,
			Stage:         cut(in.Charter.Stage, MaxTitleChars),
			PolicyVersion: in.Charter.PolicyVersion,
			ClaimID:       in.Charter.ClaimID,
			Generation:    in.Charter.Generation,
		},
		Card: Card{
			Title:  cut(in.Card.Title, MaxTitleChars),
			Body:   cut(in.Card.Body, MaxBodyChars),
			URL:    in.Card.URL,
			Column: cut(in.Card.Column, MaxTitleChars),
			Actor:  cut(in.Card.Actor, MaxTitleChars),
		},
		Limits: in.Limits,
		Budget: in.Budget,
	}

	for _, role := range in.Roster {
		if len(brief.Roster) >= MaxRoles {
			break
		}
		if role.Role == "" {
			continue
		}
		brief.Roster = append(brief.Roster, Role{
			Role:  cut(role.Role, MaxTaskKeyChars),
			Agent: cut(role.Agent, MaxTaskKeyChars),
		})
	}

	if in.Plan != nil {
		planned := &PlanBrief{Version: in.Plan.Version, Summary: cut(in.Plan.Summary, MaxSummaryChars)}
		for _, task := range in.Plan.Tasks {
			if len(planned.Tasks) >= MaxBriefedTasks {
				break
			}
			planned.Tasks = append(planned.Tasks, TaskBrief{
				Key:    cut(task.Key, MaxTaskKeyChars),
				Title:  cut(task.Title, MaxTaskTitleChars),
				Role:   cut(task.Role, MaxTaskKeyChars),
				Depth:  task.Depth,
				Status: task.Status,
			})
		}
		brief.Plan = planned
	}

	// Recent decisions are the newest the card made; the list is bounded from
	// the end so the brief keeps the most recent turns.
	start := len(in.Decisions) - MaxDecisions
	if start < 0 {
		start = 0
	}
	for _, decision := range in.Decisions[start:] {
		brief.Decisions = append(brief.Decisions, cut(decision, MaxReasonChars))
	}
	start = len(in.Notebook) - MaxNotebookEntries
	if start < 0 {
		start = 0
	}
	for _, note := range in.Notebook[start:] {
		brief.Notebook = append(brief.Notebook, cut(note, MaxReasonChars))
	}
	start = len(in.PriorAnswers) - MaxPriorAnswers
	if start < 0 {
		start = 0
	}
	for _, answer := range in.PriorAnswers[start:] {
		brief.PriorAnswers = append(brief.PriorAnswers, PriorAnswer{
			QuestionID:  cut(answer.QuestionID, MaxTaskKeyChars),
			Prompt:      cut(answer.Prompt, MaxQuestionPromptChars),
			OptionID:    cut(answer.OptionID, MaxTaskKeyChars),
			OptionLabel: cut(answer.OptionLabel, MaxOptionLabelChars),
			Reason:      cut(answer.Reason, MaxReasonChars),
			Actor:       cut(answer.Actor, MaxTitleChars),
		})
	}

	role := in.Role
	if role == "" {
		role = lesson.RoleLeader
	}
	stage := in.Stage
	if stage == "" {
		stage = in.Charter.Stage
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	selection := lesson.Select(lesson.Input{
		Lessons: in.Lessons,
		Role:    role,
		Stage:   stage,
		Now:     now,
		Policy:  in.Policy,
	})
	logger := in.Logger
	if logger == nil {
		logger = slog.Default()
	}
	for _, dropped := range selection.Dropped {
		logger.Info("lesson selection dropped a lesson",
			"lesson_id", dropped.ID, "rule", dropped.Rule, "detail", dropped.Detail)
	}
	for _, selected := range selection.Lessons {
		ref := selected.Ref
		brief.Lessons = append(brief.Lessons, BriefLesson{
			ID:         ref.ID,
			Digest:     ref.Digest,
			SourceURL:  ref.SourceURL,
			RunID:      ref.RunID,
			ReviewID:   ref.ReviewID,
			ReviewedBy: ref.ReviewedBy,
			Text:       selected.Text,
		})
	}
	return brief
}

// cut trims s and shortens it to max runes. A cut string ends in an ellipsis so
// a model reading it knows the text continues.
func cut(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 || len([]rune(s)) <= max {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:max])) + "…"
}
