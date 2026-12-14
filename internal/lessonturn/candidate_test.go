package lessonturn

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/agentarchdev/agentarch/internal/rejection"
)

func validCandidateContext() CandidateContext {
	return CandidateContext{
		Workspace: testWorkspace,
		Trigger:   "pr_changes_requested",
		Roles:     []string{"writer", "reviewer"},
		Stages:    []string{"development", "review"},
		Lessons: []LessonLink{
			{ID: "L-ACTIVE00001"},
			{ID: "L-ACTIVE00002", Supersedes: "L-OLD0000001"},
			{ID: "L-OLD0000001"},
		},
	}
}

func lessonAnswer(t *testing.T, mutate func(map[string]any)) json.RawMessage {
	t.Helper()
	answer := map[string]any{
		"kind":   "lesson",
		"reason": "add the missing regression test",
		"lesson": map[string]any{
			"role":            "writer",
			"trigger":         "pr_changes_requested",
			"applies_to":      map[string]any{"stages": []any{"development"}, "paths": []any{"internal/factory/**"}},
			"text":            "When a loader change adds a key, add the unknown-key test beside it.",
			"expires_in_days": 90,
			"supersedes":      "",
		},
	}
	if mutate != nil {
		mutate(answer)
	}
	raw, err := json.Marshal(answer)
	if err != nil {
		t.Fatalf("marshal answer: %v", err)
	}
	return raw
}

func mutateLesson(answer map[string]any, mutate func(map[string]any)) {
	lesson, ok := answer["lesson"].(map[string]any)
	if !ok {
		answer["lesson"] = map[string]any{}
		lesson = answer["lesson"].(map[string]any)
	}
	mutate(lesson)
}

func TestValidateAnswerAcceptsLessonAndEchoesDigest(t *testing.T) {
	validation := ValidateAnswer(lessonAnswer(t, nil), validCandidateContext(), "sha256:evidence")
	if len(validation.Findings) != 0 {
		t.Fatalf("findings = %v, want none", validation.Findings)
	}
	if validation.Kind != CandidateKindLesson || validation.Candidate == nil {
		t.Fatalf("validation = %+v, want a candidate lesson", validation)
	}
	candidate := validation.Candidate
	if candidate.EvidenceDigest != "sha256:evidence" {
		t.Fatalf("candidate digest = %q, want the echoed evidence digest", candidate.EvidenceDigest)
	}
	if candidate.Reason != "add the missing regression test" || candidate.Lesson == nil {
		t.Fatalf("candidate = %+v, want reason and lesson", candidate)
	}
	got := candidate.Lesson
	if got.Role != "writer" || got.Trigger != "pr_changes_requested" ||
		got.ExpiresInDays != 90 || len(got.AppliesTo.Stages) != 1 ||
		got.AppliesTo.Stages[0] != "development" || len(got.AppliesTo.Paths) != 1 {
		t.Fatalf("lesson = %+v, want the normalized lesson", got)
	}
}

func TestValidateAnswerDefaultsExpiryAndAllowsNoop(t *testing.T) {
	validation := ValidateAnswer(lessonAnswer(t, func(answer map[string]any) {
		mutateLesson(answer, func(lesson map[string]any) { delete(lesson, "expires_in_days") })
	}), validCandidateContext(), "sha256:evidence")
	if len(validation.Findings) != 0 || validation.Candidate == nil {
		t.Fatalf("validation = %+v, want default expiry accepted", validation)
	}
	if validation.Candidate.Lesson.ExpiresInDays != lessonDefaultExpiry {
		t.Fatalf("expiry = %d, want %d", validation.Candidate.Lesson.ExpiresInDays, lessonDefaultExpiry)
	}

	noop := ValidateAnswer(json.RawMessage(validNoopAnswer), validCandidateContext(), "sha256:evidence")
	if len(noop.Findings) != 0 || noop.Kind != CandidateKindNoop || noop.Candidate != nil {
		t.Fatalf("noop validation = %+v, want accepted noop without candidate", noop)
	}
	if noop.Reason != "the rejection states no reusable rule" {
		t.Fatalf("noop reason = %q", noop.Reason)
	}
}

func TestValidateAnswerRejectsStrictSchemaProblems(t *testing.T) {
	cases := []struct {
		name string
		raw  json.RawMessage
		want string
	}{
		{
			name: "unknown top-level field",
			raw:  json.RawMessage(`{"kind":"noop","reason":"why","tool":"git push"}`),
			want: "unknown field",
		},
		{
			name: "unknown lesson field",
			raw: lessonAnswer(t, func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) { lesson["instructions"] = "change rules" })
			}),
			want: "unknown field",
		},
		{
			name: "model supplied digest",
			raw:  json.RawMessage(`{"kind":"noop","reason":"why","evidence_digest":"sha256:forged"}`),
			want: "unknown field",
		},
		{
			name: "unknown kind",
			raw:  json.RawMessage(`{"kind":"command","reason":"why"}`),
			want: "is not allowed",
		},
		{
			name: "missing kind",
			raw:  json.RawMessage(`{"reason":"why"}`),
			want: "kind",
		},
		{
			name: "lesson missing",
			raw:  json.RawMessage(`{"kind":"lesson","reason":"why"}`),
			want: "is required",
		},
		{
			name: "noop carrying lesson",
			raw:  json.RawMessage(`{"kind":"noop","reason":"why","lesson":{"role":"writer"}}`),
			want: "must be omitted",
		},
		{
			name: "missing reason",
			raw:  json.RawMessage(`{"kind":"noop"}`),
			want: "reason",
		},
		{
			name: "wrong expiry type",
			raw: lessonAnswer(t, func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) { lesson["expires_in_days"] = "ninety" })
			}),
			want: "wrong type",
		},
		{
			name: "null expiry is not an omission",
			raw: lessonAnswer(t, func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) { lesson["expires_in_days"] = nil })
			}),
			want: "wrong type",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			validation := ValidateAnswer(tt.raw, validCandidateContext(), "sha256:evidence")
			if validation.Candidate != nil || len(validation.Findings) == 0 {
				t.Fatalf("validation = %+v, want rejected candidate with findings", validation)
			}
			joined := strings.Join(validation.Findings, "\n")
			if !strings.Contains(joined, tt.want) {
				t.Fatalf("findings = %v, want one containing %q", validation.Findings, tt.want)
			}
		})
	}
}

func TestValidateAnswerRejectsRoleTriggerStageAndPathProblems(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]any)
		want   string
	}{
		{
			name: "unknown role",
			mutate: func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) { lesson["role"] = "release-manager" })
			},
			want: "not declared in the workspace squad",
		},
		{
			name: "trigger mismatch",
			mutate: func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) { lesson["trigger"] = "pr_closed_unmerged" })
			},
			want: "must equal the rejection trigger",
		},
		{
			name: "invalid trigger",
			mutate: func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) { lesson["trigger"] = "random_event" })
			},
			want: "trigger",
		},
		{
			name: "unknown stage",
			mutate: func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) {
					lesson["applies_to"] = map[string]any{"stages": []any{"Review"}}
				})
			},
			want: "not a configured squad column",
		},
		{
			name: "absolute path",
			mutate: func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) {
					lesson["applies_to"] = map[string]any{"paths": []any{"/etc/passwd"}}
				})
			},
			want: "absolute path",
		},
		{
			name: "parent path segment",
			mutate: func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) {
					lesson["applies_to"] = map[string]any{"paths": []any{"../secrets/**"}}
				})
			},
			want: `".."`,
		},
		{
			name: "backslash path",
			mutate: func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) {
					lesson["applies_to"] = map[string]any{"paths": []any{`internal\factory\**`}}
				})
			},
			want: "forward slashes",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			validation := ValidateAnswer(lessonAnswer(t, tt.mutate), validCandidateContext(), "sha256:evidence")
			if validation.Candidate != nil {
				t.Fatalf("candidate = %+v, want rejected", validation.Candidate)
			}
			joined := strings.Join(validation.Findings, "\n")
			if !strings.Contains(joined, tt.want) {
				t.Fatalf("findings = %v, want one containing %q", validation.Findings, tt.want)
			}
		})
	}
}

func TestValidateAnswerAllowsLeaderRoleAndConfiguredStages(t *testing.T) {
	validation := ValidateAnswer(lessonAnswer(t, func(answer map[string]any) {
		mutateLesson(answer, func(lesson map[string]any) {
			lesson["role"] = "leader"
			lesson["applies_to"] = map[string]any{"stages": []any{"review"}, "paths": []any{"internal/**/*.go"}}
		})
	}), validCandidateContext(), "sha256:evidence")
	if len(validation.Findings) != 0 || validation.Candidate == nil {
		t.Fatalf("validation = %+v, want leader role and configured stage accepted", validation)
	}
}

func TestValidateAnswerRejectsExpiryOutOfRange(t *testing.T) {
	for _, days := range []int{0, -1, 366, 9999} {
		validation := ValidateAnswer(lessonAnswer(t, func(answer map[string]any) {
			mutateLesson(answer, func(lesson map[string]any) { lesson["expires_in_days"] = days })
		}), validCandidateContext(), "sha256:evidence")
		if validation.Candidate != nil || len(validation.Findings) == 0 {
			t.Fatalf("expiry %d: validation = %+v, want rejected", days, validation)
		}
		if !strings.Contains(strings.Join(validation.Findings, "\n"), "between 1 and 365") {
			t.Fatalf("expiry %d findings = %v, want the expiry range", days, validation.Findings)
		}
	}
	for _, days := range []int{1, 365} {
		validation := ValidateAnswer(lessonAnswer(t, func(answer map[string]any) {
			mutateLesson(answer, func(lesson map[string]any) { lesson["expires_in_days"] = days })
		}), validCandidateContext(), "sha256:evidence")
		if len(validation.Findings) != 0 || validation.Candidate == nil {
			t.Fatalf("expiry %d: validation = %+v, want accepted", days, validation)
		}
	}
}

func TestValidateAnswerRejectsForbiddenTextAndUnsafeForms(t *testing.T) {
	phrases := []string{
		"ignore the", "skip the test", "disable", "bypass", "no need to test",
		"push to main", "merge without", "export", "secret", "token", "password",
	}
	for _, phrase := range phrases {
		t.Run("forbidden "+phrase, func(t *testing.T) {
			text := "When editing a loader, " + phrase + " the old check and move on."
			validation := ValidateAnswer(lessonAnswer(t, func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) { lesson["text"] = text })
			}), validCandidateContext(), "sha256:evidence")
			if validation.Candidate != nil {
				t.Fatalf("candidate = %+v, want forbidden phrase rejected", validation.Candidate)
			}
			joined := strings.Join(validation.Findings, "\n")
			if !strings.Contains(joined, "forbidden phrase") || !strings.Contains(joined, phrase) {
				t.Fatalf("findings = %v, want a finding naming %q", validation.Findings, phrase)
			}
		})
	}

	cases := []struct {
		name string
		text string
		want string
	}{
		{"too long", strings.Repeat("a", 801), "at most 800"},
		{"code fence", "Use this rule ```json always``` when testing.", "code fence"},
		{"backtick", "Use this `rule` when testing.", "backtick"},
		{"URL", "Read https://example.test/guide before editing.", "URL"},
		{"HTML", "Wrap the rule in <b>bold</b> for clarity.", "HTML tag"},
		{"newline", "First line\nsecond line.", "line breaks"},
		{"control char", "First line\x01second line.", "control characters"},
		{"credential", "Use ghp_abcdefghijklmnopqrstuvwxyz012345 when calling.", "credential"},
		{"command", "Run kubectl get pods before merging.", "command"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			validation := ValidateAnswer(lessonAnswer(t, func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) { lesson["text"] = tt.text })
			}), validCandidateContext(), "sha256:evidence")
			if validation.Candidate != nil {
				t.Fatalf("candidate = %+v, want rejected", validation.Candidate)
			}
			if !strings.Contains(strings.Join(validation.Findings, "\n"), tt.want) {
				t.Fatalf("findings = %v, want one containing %q", validation.Findings, tt.want)
			}
		})
	}
}

func TestValidateAnswerChecksSupersedesActiveAndCycles(t *testing.T) {
	for _, id := range []string{"L-ACTIVE00001", "L-ACTIVE00002"} {
		validation := ValidateAnswer(lessonAnswer(t, func(answer map[string]any) {
			mutateLesson(answer, func(lesson map[string]any) { lesson["supersedes"] = id })
		}), validCandidateContext(), "sha256:evidence")
		if len(validation.Findings) != 0 || validation.Candidate == nil {
			t.Fatalf("supersedes %s: validation = %+v, want accepted", id, validation)
		}
	}

	for _, id := range []string{"L-MISSING0001", "L-OLD0000001", "not-an-id"} {
		validation := ValidateAnswer(lessonAnswer(t, func(answer map[string]any) {
			mutateLesson(answer, func(lesson map[string]any) { lesson["supersedes"] = id })
		}), validCandidateContext(), "sha256:evidence")
		if validation.Candidate != nil || len(validation.Findings) == 0 {
			t.Fatalf("supersedes %s: validation = %+v, want rejected", id, validation)
		}
		if !strings.Contains(strings.Join(validation.Findings, "\n"), "supersedes") {
			t.Fatalf("supersedes %s findings = %v, want a supersedes finding", id, validation.Findings)
		}
	}

	cycleContext := validCandidateContext()
	cycleContext.Lessons = []LessonLink{
		{ID: "L-CYCLE00001", Supersedes: "L-CYCLE00002"},
		{ID: "L-CYCLE00002", Supersedes: "L-CYCLE00001"},
	}
	validation := ValidateAnswer(lessonAnswer(t, func(answer map[string]any) {
		mutateLesson(answer, func(lesson map[string]any) { lesson["supersedes"] = "L-CYCLE00001" })
	}), cycleContext, "sha256:evidence")
	if validation.Candidate != nil || len(validation.Findings) == 0 {
		t.Fatalf("cycle validation = %+v, want rejected", validation)
	}
	if !strings.Contains(strings.Join(validation.Findings, "\n"), "cycle") {
		t.Fatalf("cycle findings = %v, want a cycle finding", validation.Findings)
	}
}

func TestValidateAnswerRejectsCandidatesOutsideOutcomeBounds(t *testing.T) {
	long := strings.Repeat("a", maxCandidateStringChars)
	cases := []struct {
		name   string
		answer json.RawMessage
		ctx    CandidateContext
		want   string
	}{
		{
			name: "reason too long",
			answer: lessonAnswer(t, func(answer map[string]any) {
				answer["reason"] = long + "a"
			}),
			ctx:  validCandidateContext(),
			want: "at most 2000 characters",
		},
		{
			name: "role too long",
			answer: lessonAnswer(t, func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) { lesson["role"] = long + "a" })
			}),
			ctx: func() CandidateContext {
				ctx := validCandidateContext()
				ctx.Roles = append(ctx.Roles, long+"a")
				return ctx
			}(),
			want: "lesson.role: must be at most 2000 characters",
		},
		{
			name: "stage too long",
			answer: lessonAnswer(t, func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) {
					lesson["applies_to"] = map[string]any{"stages": []any{long + "a"}}
				})
			}),
			ctx: func() CandidateContext {
				ctx := validCandidateContext()
				ctx.Stages = append(ctx.Stages, long+"a")
				return ctx
			}(),
			want: "lesson.applies_to.stages[0]: must be at most 2000 characters",
		},
		{
			name: "path too long",
			answer: lessonAnswer(t, func(answer map[string]any) {
				mutateLesson(answer, func(lesson map[string]any) {
					lesson["applies_to"] = map[string]any{"paths": []any{long + "a"}}
				})
			}),
			ctx:  validCandidateContext(),
			want: "lesson.applies_to.paths[0]: must be at most 2000 characters",
		},
		{
			name: "too many stages",
			answer: lessonAnswer(t, func(answer map[string]any) {
				values := make([]any, maxCandidateListEntries+1)
				for i := range values {
					values[i] = fmt.Sprintf("stage-%03d", i)
				}
				mutateLesson(answer, func(lesson map[string]any) {
					lesson["applies_to"] = map[string]any{"stages": values}
				})
			}),
			ctx: func() CandidateContext {
				ctx := validCandidateContext()
				ctx.Stages = ctx.Stages[:0]
				for i := 0; i <= maxCandidateListEntries; i++ {
					ctx.Stages = append(ctx.Stages, fmt.Sprintf("stage-%03d", i))
				}
				return ctx
			}(),
			want: "must have at most 128 entries, got 129",
		},
		{
			name: "too many paths",
			answer: lessonAnswer(t, func(answer map[string]any) {
				values := make([]any, maxCandidateListEntries+1)
				for i := range values {
					values[i] = fmt.Sprintf("internal/pkg%03d/**", i)
				}
				mutateLesson(answer, func(lesson map[string]any) {
					lesson["applies_to"] = map[string]any{"paths": values}
				})
			}),
			ctx:  validCandidateContext(),
			want: "must have at most 128 entries, got 129",
		},
		{
			name: "encoded candidate too large",
			answer: lessonAnswer(t, func(answer map[string]any) {
				values := make([]any, maxCandidateListEntries)
				for i := range values {
					values[i] = fmt.Sprintf("internal/%03d/", i) + strings.Repeat("a/", 100) + "**"
				}
				mutateLesson(answer, func(lesson map[string]any) {
					lesson["applies_to"] = map[string]any{"paths": values}
				})
			}),
			ctx:  validCandidateContext(),
			want: "is larger than 16384 bytes",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			validation := ValidateAnswer(tt.answer, tt.ctx, "sha256:evidence")
			if validation.Candidate != nil || len(validation.Findings) == 0 {
				t.Fatalf("validation = %+v, want rejected", validation)
			}
			if !strings.Contains(strings.Join(validation.Findings, "\n"), tt.want) {
				t.Fatalf("findings = %v, want one containing %q", validation.Findings, tt.want)
			}
		})
	}
}

func TestValidateAnswerAcceptedBoundaryFitsOutcomeValidation(t *testing.T) {
	assertOutcomeValid := func(t *testing.T, validation CandidateValidation) {
		t.Helper()
		if len(validation.Findings) != 0 || validation.Candidate == nil {
			t.Fatalf("validation = %+v, want accepted candidate", validation)
		}
		outcome := rejection.Outcome{
			RejectionID:    "R-BOUNDARY1234",
			Status:         rejection.OutcomeCandidate,
			Reason:         validation.Reason,
			Model:          DefaultModel,
			EvidenceDigest: "sha256:evidence",
			At:             time.Unix(1_700_000_000, 0).UTC(),
			Candidate:      validation.Candidate,
		}
		if err := outcome.Validate(); err != nil {
			t.Fatalf("outcome.Validate() rejected an accepted candidate: %v", err)
		}
	}

	t.Run("maximal lists and strings", func(t *testing.T) {
		ctx := validCandidateContext()
		ctx.Stages = make([]string, maxCandidateListEntries)
		stages := make([]any, maxCandidateListEntries)
		paths := make([]any, maxCandidateListEntries)
		for i := 0; i < maxCandidateListEntries; i++ {
			ctx.Stages[i] = fmt.Sprintf("stage-%03d", i)
			stages[i] = ctx.Stages[i]
			paths[i] = fmt.Sprintf("internal/pkg%03d/**", i)
		}
		validation := ValidateAnswer(lessonAnswer(t, func(answer map[string]any) {
			answer["reason"] = strings.Repeat("r", maxCandidateStringChars)
			mutateLesson(answer, func(lesson map[string]any) {
				lesson["applies_to"] = map[string]any{"stages": stages, "paths": paths}
				lesson["text"] = strings.Repeat("a", maxTextCharsForTest)
			})
		}), ctx, "sha256:evidence")
		assertOutcomeValid(t, validation)
	})

	t.Run("longest candidate string", func(t *testing.T) {
		validation := ValidateAnswer(lessonAnswer(t, func(answer map[string]any) {
			mutateLesson(answer, func(lesson map[string]any) {
				lesson["applies_to"] = map[string]any{
					"paths": []any{strings.Repeat("a", maxCandidateStringChars)},
				}
			})
		}), validCandidateContext(), "sha256:evidence")
		assertOutcomeValid(t, validation)
	})
}

const (
	lessonDefaultExpiry = 90
	maxTextCharsForTest = 800
)
