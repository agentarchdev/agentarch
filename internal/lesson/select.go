package lesson

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Policy carries the workspace policy values a lesson text must not contradict.
// Nil fields mean the workspace declares no such bound.
type Policy struct {
	TimeoutDefaultSeconds *int     `json:"timeout_default_seconds,omitempty"`
	TimeoutMaxSeconds     *int     `json:"timeout_max_seconds,omitempty"`
	BudgetDefaultUSD      *float64 `json:"budget_default_usd,omitempty"`
	BudgetMaxUSD          *float64 `json:"budget_max_usd,omitempty"`
}

// Input is everything selection depends on. Selection is a pure function of
// this value: the same snapshot, role, stage, paths, time and policy produce
// the same order and the same selected text.
type Input struct {
	Lessons []Lesson
	Role    string
	Stage   string
	// Paths are the repository paths the turn or run is likely to touch. A
	// path-scoped lesson with no matching path is still eligible, at a lower
	// rank, so a lesson is not invisible on the card it was written for.
	Paths  []string
	Now    time.Time
	Policy Policy
}

// Selected is one lesson chosen for a brief or coding run. Text is capped to
// MaxBriefTextChars; Lesson keeps the full record.
type Selected struct {
	Lesson Lesson    `json:"lesson"`
	Ref    LessonRef `json:"ref"`
	Text   string    `json:"text"`
}

// Dropped records why a lesson was not selected, for one log line per brief.
type Dropped struct {
	ID     string `json:"id"`
	Rule   string `json:"rule"`
	Detail string `json:"detail,omitempty"`
}

// Selection is the deterministic result of Select.
type Selection struct {
	Lessons []Selected `json:"lessons"`
	Dropped []Dropped  `json:"dropped,omitempty"`
}

// Select chooses and caps the lessons for one role and stage at one time.
//
// Eligibility excludes expired, superseded, wrong-role and wrong-stage lessons.
// A lesson whose text conflicts with the forbidden patterns, URLs or the
// workspace policy values is dropped with rule lesson_conflict. Ranking is:
// exact role and stage, role with no stage restriction, path match, more
// sources, newest created_at, id ascending. Caps are MaxBriefLessons,
// MaxBriefTextChars per lesson (with an ellipsis) and MaxBriefTotalChars total.
func Select(input Input) Selection {
	lessons := append([]Lesson(nil), input.Lessons...)
	sort.Slice(lessons, func(i, j int) bool { return lessons[i].ID < lessons[j].ID })

	var selection Selection
	active := make([]Lesson, 0, len(lessons))
	for _, item := range lessons {
		if item.Expired(input.Now) {
			selection.Dropped = append(selection.Dropped, Dropped{ID: item.ID, Rule: "lesson_expired"})
			continue
		}
		active = append(active, item)
	}

	superseded := make(map[string]bool, len(active))
	for _, item := range active {
		if item.Supersedes != "" && item.Supersedes != item.ID {
			superseded[item.Supersedes] = true
		}
	}

	type candidate struct {
		lesson      Lesson
		stageRank   int
		pathMatched bool
	}
	candidates := make([]candidate, 0, len(active))
	for _, item := range active {
		if superseded[item.ID] {
			selection.Dropped = append(selection.Dropped, Dropped{ID: item.ID, Rule: "lesson_superseded"})
			continue
		}
		if item.Role != input.Role {
			selection.Dropped = append(selection.Dropped, Dropped{ID: item.ID, Rule: "lesson_role_mismatch"})
			continue
		}
		stageRank := 0
		switch {
		case len(item.AppliesTo.Stages) == 0:
			stageRank = 1
		case containsString(item.AppliesTo.Stages, input.Stage):
			stageRank = 2
		default:
			selection.Dropped = append(selection.Dropped, Dropped{ID: item.ID, Rule: "lesson_stage_mismatch"})
			continue
		}

		conflicts := append(TextConflicts(item.Text), PolicyConflicts(item.Text, input.Policy)...)
		if len(conflicts) > 0 {
			rules := make([]string, 0, len(conflicts))
			seen := make(map[string]bool, len(conflicts))
			for _, conflict := range conflicts {
				if !seen[conflict.Rule] {
					seen[conflict.Rule] = true
					rules = append(rules, conflict.Rule)
				}
			}
			selection.Dropped = append(selection.Dropped, Dropped{
				ID: item.ID, Rule: "lesson_conflict", Detail: strings.Join(rules, ","),
			})
			continue
		}

		candidates = append(candidates, candidate{
			lesson:      item,
			stageRank:   stageRank,
			pathMatched: len(item.AppliesTo.Paths) == 0 || matchPaths(item.AppliesTo.Paths, input.Paths),
		})
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		left, right := candidates[i], candidates[j]
		if left.stageRank != right.stageRank {
			return left.stageRank > right.stageRank
		}
		if left.pathMatched != right.pathMatched {
			return left.pathMatched
		}
		if len(left.lesson.Sources) != len(right.lesson.Sources) {
			return len(left.lesson.Sources) > len(right.lesson.Sources)
		}
		if !left.lesson.CreatedAt.Equal(right.lesson.CreatedAt) {
			return left.lesson.CreatedAt.After(right.lesson.CreatedAt)
		}
		return left.lesson.ID < right.lesson.ID
	})

	total := 0
	for index, item := range candidates {
		if len(selection.Lessons) >= MaxBriefLessons {
			for _, skipped := range candidates[index:] {
				selection.Dropped = append(selection.Dropped, Dropped{
					ID: skipped.lesson.ID, Rule: "lesson_cap",
					Detail: fmt.Sprintf("brief carries at most %d lessons", MaxBriefLessons),
				})
			}
			break
		}
		text := capText(item.lesson.Text, MaxBriefTextChars)
		length := utf8.RuneCountInString(text)
		if total+length > MaxBriefTotalChars {
			for _, skipped := range candidates[index:] {
				selection.Dropped = append(selection.Dropped, Dropped{
					ID: skipped.lesson.ID, Rule: "lesson_cap",
					Detail: fmt.Sprintf("brief carries at most %d characters", MaxBriefTotalChars),
				})
			}
			break
		}
		total += length
		selection.Lessons = append(selection.Lessons, Selected{
			Lesson: item.lesson,
			Ref:    item.lesson.Ref(),
			Text:   text,
		})
	}
	return selection
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// capText cuts text to at most limit runes, appending an ellipsis when it cuts.
func capText(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	if limit <= 3 {
		return string(runes[:limit])
	}
	return string(runes[:limit-3]) + "..."
}

// matchPaths reports whether any pattern matches any path. A glob supports "*"
// and "?" within a segment and "**" across zero or more segments.
func matchPaths(patterns, paths []string) bool {
	for _, pattern := range patterns {
		for _, candidate := range paths {
			if globMatch(pattern, candidate) {
				return true
			}
		}
	}
	return false
}

func globMatch(pattern, name string) bool {
	patternSegments := strings.Split(pattern, "/")
	nameSegments := strings.Split(name, "/")
	var match func(int, int) bool
	match = func(pi, ni int) bool {
		if pi == len(patternSegments) {
			return ni == len(nameSegments)
		}
		segment := patternSegments[pi]
		if segment == "**" {
			// "**" matches zero segments, or consumes one and stays active.
			if match(pi+1, ni) {
				return true
			}
			return ni < len(nameSegments) && match(pi, ni+1)
		}
		if ni >= len(nameSegments) {
			return false
		}
		ok, err := path.Match(segment, nameSegments[ni])
		if err != nil || !ok {
			return false
		}
		return match(pi+1, ni+1)
	}
	return match(0, 0)
}

var (
	timeoutValuePattern = regexp.MustCompile(`(?i)\b(?:timeout|timeout_seconds|max_seconds)\b\s*(?:of|is|=|:|to)?\s*(\d+)`)
	budgetValuePattern  = regexp.MustCompile(`(?i)\b(?:budget|budget_usd|max_budget)\b\s*(?:of|is|=|:|to)?\s*\$?\s*(\d+(?:\.\d+)?)`)
)

// PolicyConflicts reports a lesson text that names a timeout or budget value
// differing from the workspace's current policy. Naming either the declared
// default or the declared max is allowed. The text is normalized first so
// invisible Unicode whitespace cannot hide a contradictory value.
func PolicyConflicts(text string, policy Policy) []Violation {
	var violations []Violation
	text, _ = sanitizeForMatch(text)
	if policy.TimeoutDefaultSeconds != nil || policy.TimeoutMaxSeconds != nil {
		conflict := false
		for _, match := range timeoutValuePattern.FindAllStringSubmatch(text, -1) {
			value, err := strconv.Atoi(match[1])
			if err != nil {
				continue
			}
			if policy.TimeoutDefaultSeconds != nil && value == *policy.TimeoutDefaultSeconds {
				continue
			}
			if policy.TimeoutMaxSeconds != nil && value == *policy.TimeoutMaxSeconds {
				continue
			}
			conflict = true
			break
		}
		if conflict {
			violations = append(violations, Violation{
				Rule: "policy.timeout", Field: "text",
				Message: "names a timeout value that differs from the workspace policy",
			})
		}
	}
	if policy.BudgetDefaultUSD != nil || policy.BudgetMaxUSD != nil {
		conflict := false
		for _, match := range budgetValuePattern.FindAllStringSubmatch(text, -1) {
			value, err := strconv.ParseFloat(match[1], 64)
			if err != nil {
				continue
			}
			if policy.BudgetDefaultUSD != nil && value == *policy.BudgetDefaultUSD {
				continue
			}
			if policy.BudgetMaxUSD != nil && value == *policy.BudgetMaxUSD {
				continue
			}
			conflict = true
			break
		}
		if conflict {
			violations = append(violations, Violation{
				Rule: "policy.budget_usd", Field: "text",
				Message: "names a budget value that differs from the workspace policy",
			})
		}
	}
	return violations
}
