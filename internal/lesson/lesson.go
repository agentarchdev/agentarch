// Package lesson defines the lesson file schema, its deterministic text lint,
// validation helpers and brief selection.
//
// A lesson is a short, reviewable sentence with a scope and provenance. It is
// never an instruction: the schema has no field that changes a rule, and the
// loader and selector apply the same lint and conflict checks so a candidate
// that would be refused at review fails the same way everywhere.
package lesson

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Bounds and defaults from the specification.
const (
	// MaxTextChars bounds one lesson's text.
	MaxTextChars = 800
	// DefaultExpiryDays is the default lifetime of a lesson.
	DefaultExpiryDays = 90
	// MaxExpiryDays is the longest lifetime a lesson may declare.
	MaxExpiryDays = 365
	// MaxFileBytes bounds one lesson file.
	MaxFileBytes = 4 * 1024
	// MaxFiles bounds one workspace's lesson files.
	MaxFiles = 64
	// MaxWorkspaceBytes bounds one workspace's total lesson bytes.
	MaxWorkspaceBytes = 128 * 1024
	// MaxBriefLessons bounds the lessons one brief carries.
	MaxBriefLessons = 8
	// MaxBriefTextChars bounds one lesson's text in a brief.
	MaxBriefTextChars = 600
	// MaxBriefTotalChars bounds the total lesson text in a brief.
	MaxBriefTotalChars = 4000
)

// The triggers a lesson may name.
const (
	TriggerPRChangesRequested = "pr_changes_requested"
	TriggerPRClosedUnmerged   = "pr_closed_unmerged"
	TriggerApprovalRejected   = "approval_rejected"
	TriggerBoardRework        = "board_rework"
)

// Built-in names in the schema.
const (
	// RoleLeader is the leader role, valid even when no squad member declares it.
	RoleLeader = "leader"
	// AuthorLessonTurn is the author a lesson turn writes.
	AuthorLessonTurn = "lesson-turn"
	// AuthorHumanPrefix marks a lesson written by a person: human:<login>.
	AuthorHumanPrefix = "human:"
)

var idPattern = regexp.MustCompile(`^L-[A-Z0-9]{10,32}$`)

// Lesson is one validated lesson. Digest is the sha256 of the raw lesson file;
// it is kept for LessonRef and deliberately left out of the canonical snapshot
// payload, so a comment-only edit changes the ref digest without moving the
// configuration version.
type Lesson struct {
	ID         string    `yaml:"id" json:"id"`
	Workspace  string    `yaml:"workspace" json:"workspace"`
	Role       string    `yaml:"role" json:"role"`
	Trigger    string    `yaml:"trigger" json:"trigger"`
	AppliesTo  AppliesTo `yaml:"applies_to" json:"applies_to"`
	Sources    []Source  `yaml:"sources" json:"sources"`
	Text       string    `yaml:"text" json:"text"`
	CreatedAt  time.Time `yaml:"created_at" json:"created_at"`
	ExpiresAt  time.Time `yaml:"expires_at" json:"expires_at"`
	Author     string    `yaml:"author" json:"author"`
	Supersedes string    `yaml:"supersedes" json:"supersedes,omitempty"`
	Digest     string    `yaml:"-" json:"digest,omitempty"`
}

// AppliesTo narrows a lesson to stages and repository-relative path globs. An
// empty list means no restriction on that dimension.
type AppliesTo struct {
	Stages []string `yaml:"stages,omitempty" json:"stages,omitempty"`
	Paths  []string `yaml:"paths,omitempty" json:"paths,omitempty"`
}

// Source records the review a lesson came from.
type Source struct {
	RunID       string    `yaml:"run_id" json:"run_id"`
	ClaimID     string    `yaml:"claim_id,omitempty" json:"claim_id,omitempty"`
	CardURL     string    `yaml:"card_url,omitempty" json:"card_url,omitempty"`
	PullRequest string    `yaml:"pull_request,omitempty" json:"pull_request,omitempty"`
	ReviewID    string    `yaml:"review_id,omitempty" json:"review_id,omitempty"`
	ReviewURL   string    `yaml:"review_url,omitempty" json:"review_url,omitempty"`
	DeliveryID  string    `yaml:"delivery_id,omitempty" json:"delivery_id,omitempty"`
	ReviewedBy  string    `yaml:"reviewed_by" json:"reviewed_by"`
	ReviewedAt  time.Time `yaml:"reviewed_at" json:"reviewed_at"`
}

// LessonRef is the traceability record a turn or run keeps for a cited lesson.
type LessonRef struct {
	ID         string `json:"id"`
	Digest     string `json:"digest"`
	SourceURL  string `json:"source_url"`
	RunID      string `json:"run_id,omitempty"`
	ReviewID   string `json:"review_id,omitempty"`
	ReviewedBy string `json:"reviewed_by,omitempty"`
}

// Ref builds the traceability reference for a lesson from its first source.
func (l Lesson) Ref() LessonRef {
	ref := LessonRef{ID: l.ID, Digest: l.Digest}
	if len(l.Sources) == 0 {
		return ref
	}
	ref.RunID = l.Sources[0].RunID
	ref.ReviewedBy = l.Sources[0].ReviewedBy
	for _, source := range l.Sources {
		if ref.SourceURL == "" && source.ReviewURL != "" {
			ref.SourceURL = source.ReviewURL
		}
		if ref.ReviewID == "" && source.ReviewID != "" {
			ref.ReviewID = source.ReviewID
		}
		if ref.RunID == "" {
			ref.RunID = source.RunID
		}
		if ref.ReviewedBy == "" {
			ref.ReviewedBy = source.ReviewedBy
		}
	}
	if ref.SourceURL == "" {
		for _, source := range l.Sources {
			if source.PullRequest != "" {
				ref.SourceURL = source.PullRequest
				break
			}
			if source.CardURL != "" {
				ref.SourceURL = source.CardURL
				break
			}
		}
	}
	return ref
}

// Expired reports whether the lesson is expired at now. Expiry is a calendar
// fact checked at selection time, never part of the snapshot version.
func (l Lesson) Expired(now time.Time) bool {
	return !now.Before(l.ExpiresAt)
}

// Violation is one lint or validation finding. Field names the schema path at
// fault (empty when the rule applies to the lesson as a whole).
type Violation struct {
	Rule    string
	Field   string
	Message string
}

// Error implements error.
func (v Violation) Error() string { return v.Message }

// CheckID validates the lesson id grammar: L- followed by 10 to 32 uppercase
// letters or digits.
func CheckID(id string) error {
	if id == "" {
		return errors.New("is required")
	}
	if !idPattern.MatchString(id) {
		return fmt.Errorf("must be L- followed by 10 to 32 uppercase letters or digits, got %q", id)
	}
	return nil
}

// CheckTrigger validates the trigger enum.
func CheckTrigger(trigger string) error {
	switch trigger {
	case "":
		return errors.New("is required")
	case TriggerPRChangesRequested, TriggerPRClosedUnmerged, TriggerApprovalRejected, TriggerBoardRework:
		return nil
	default:
		return fmt.Errorf("unknown trigger %q: one of %s, %s, %s or %s",
			trigger, TriggerPRChangesRequested, TriggerPRClosedUnmerged,
			TriggerApprovalRejected, TriggerBoardRework)
	}
}

// CheckAuthor validates lesson-turn or human:<login>.
func CheckAuthor(author string) error {
	switch {
	case author == "":
		return errors.New("is required")
	case author == AuthorLessonTurn:
		return nil
	case strings.HasPrefix(author, AuthorHumanPrefix):
		login := strings.TrimPrefix(author, AuthorHumanPrefix)
		if login == "" {
			return errors.New("human:<login> requires a login")
		}
		for _, r := range login {
			if unicode.IsSpace(r) || unicode.IsControl(r) {
				return fmt.Errorf("human login %q must not contain whitespace or control characters", login)
			}
		}
		return nil
	default:
		return fmt.Errorf("must be %q or %s<login>, got %q", AuthorLessonTurn, AuthorHumanPrefix, author)
	}
}

// CheckPath validates one repository-relative path glob.
func CheckPath(pattern string) error {
	if pattern == "" {
		return errors.New("is required")
	}
	for _, r := range pattern {
		if unicode.IsControl(r) {
			return errors.New("must not contain control characters")
		}
	}
	if strings.Contains(pattern, `\`) {
		return errors.New("must use forward slashes")
	}
	if strings.HasPrefix(pattern, "/") || (len(pattern) >= 2 && pattern[1] == ':') {
		return errors.New("must be a repository-relative glob, not an absolute path")
	}
	for _, segment := range strings.Split(pattern, "/") {
		switch segment {
		case "":
			return errors.New("must not contain an empty path segment")
		case ".":
			return errors.New(`must not contain "." segments`)
		case "..":
			return errors.New(`must not contain ".."`)
		}
		if segment == "**" {
			continue
		}
		if _, err := path.Match(segment, ""); err != nil {
			return fmt.Errorf("invalid glob %q in %q", segment, pattern)
		}
	}
	return nil
}

// CheckRole validates a role against the workspace squad's member roles.
// leader is always valid: it names the leader agent rather than a member role.
func CheckRole(role string, roles map[string]bool) error {
	if role == "" {
		return errors.New("is required")
	}
	if role == RoleLeader {
		return nil
	}
	if !roles[role] {
		return fmt.Errorf("role %q is not declared in the workspace squad", role)
	}
	return nil
}

// CheckStage validates one stage against the workspace squad's configured
// columns.
func CheckStage(stage string, stages map[string]bool) error {
	if stage == "" {
		return errors.New("must not be empty")
	}
	if !stages[stage] {
		return fmt.Errorf("stage %q is not a configured squad column", stage)
	}
	return nil
}

// CheckSource validates one source entry. index is used to name the field.
func CheckSource(index int, source Source) []Violation {
	prefix := fmt.Sprintf("sources[%d]", index)
	var violations []Violation
	if strings.TrimSpace(source.RunID) == "" {
		violations = append(violations, Violation{
			Rule: "required", Field: prefix + ".run_id", Message: "run_id is required",
		})
	}
	if strings.TrimSpace(source.ReviewedBy) == "" {
		violations = append(violations, Violation{
			Rule: "required", Field: prefix + ".reviewed_by", Message: "reviewed_by is required",
		})
	}
	if source.ReviewedAt.IsZero() {
		violations = append(violations, Violation{
			Rule: "required", Field: prefix + ".reviewed_at", Message: "reviewed_at is required",
		})
	}
	if strings.TrimSpace(source.ReviewURL) == "" && strings.TrimSpace(source.ReviewID) == "" {
		violations = append(violations, Violation{
			Rule: "required", Field: prefix, Message: "one of review_url or review_id is required",
		})
	}
	return violations
}

// CheckTimes validates the lesson's lifetime: expires_at must be after
// created_at and at most MaxExpiryDays later.
func CheckTimes(createdAt, expiresAt time.Time) []Violation {
	var violations []Violation
	if createdAt.IsZero() {
		violations = append(violations, Violation{
			Rule: "required", Field: "created_at", Message: "is required",
		})
	}
	if expiresAt.IsZero() {
		violations = append(violations, Violation{
			Rule: "required", Field: "expires_at", Message: "is required",
		})
	}
	if violations != nil {
		return violations
	}
	switch {
	case !expiresAt.After(createdAt):
		violations = append(violations, Violation{
			Rule: "order", Field: "expires_at", Message: "must be after created_at",
		})
	case expiresAt.Sub(createdAt) > MaxExpiryDays*24*time.Hour:
		violations = append(violations, Violation{
			Rule: "max_expiry", Field: "expires_at",
			Message: fmt.Sprintf("must be at most %d days after created_at", MaxExpiryDays),
		})
	}
	return violations
}

// CheckSupersedes validates a supersedes link against the lesson's own id. The
// loader checks that the target exists; SupersedesCycles checks the graph.
func CheckSupersedes(id, supersedes string) error {
	if supersedes == "" {
		return nil
	}
	if supersedes == id {
		return errors.New("must not name the lesson itself")
	}
	if err := CheckID(supersedes); err != nil {
		return fmt.Errorf("must name a lesson id: %s", err)
	}
	return nil
}

// SupersedesCycles returns every cycle in the supersedes graph, sorted by the
// cycle's first id. Each returned cycle repeats its first id at the end, so
// callers can render "L-A -> L-B -> L-A".
func SupersedesCycles(edges map[string]string) [][]string {
	ids := make([]string, 0, len(edges))
	for id := range edges {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	const (
		unvisited = 0
		active    = 1
		done      = 2
	)
	state := make(map[string]int, len(edges))
	var (
		cycles [][]string
		path   []string
	)
	var walk func(string, map[string]int)
	walk = func(id string, index map[string]int) {
		switch state[id] {
		case done:
			return
		case active:
			start := index[id]
			cycle := append([]string(nil), path[start:]...)
			cycle = append(cycle, id)
			cycles = append(cycles, cycle)
			return
		}
		state[id] = active
		index[id] = len(path)
		path = append(path, id)
		if next, ok := edges[id]; ok && next != "" {
			walk(next, index)
		}
		path = path[:len(path)-1]
		delete(index, id)
		state[id] = done
	}
	for _, id := range ids {
		if state[id] == unvisited {
			walk(id, map[string]int{})
		}
	}
	return cycles
}
