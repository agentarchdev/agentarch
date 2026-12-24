package lesson

import (
	"strings"
	"testing"
	"time"
)

func baseLesson() Lesson {
	created := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	return Lesson{
		ID:        "L-01J9Z6K3Q8",
		Workspace: "ws",
		Role:      "writer",
		Trigger:   TriggerPRChangesRequested,
		AppliesTo: AppliesTo{Stages: []string{"development"}, Paths: []string{"internal/factory/**"}},
		Sources: []Source{{
			RunID:      "run-1",
			ReviewID:   "456",
			ReviewURL:  "https://github.com/agentarchdev/agentarch/pull/1#pullrequestreview-456",
			ReviewedBy: "alice",
			ReviewedAt: created,
		}},
		Text:      "When a loader change adds a key, add the unknown-key test beside it.",
		CreatedAt: created,
		ExpiresAt: created.Add(90 * 24 * time.Hour),
		Author:    AuthorLessonTurn,
		Digest:    "digest",
	}
}

func TestCheckID(t *testing.T) {
	valid := []string{
		"L-01J9Z6K3Q8",
		"L-ABCDEFGHIJ",
		"L-0123456789ABCDEFGHIJ0123456789AB",
	}
	for _, id := range valid {
		if err := CheckID(id); err != nil {
			t.Fatalf("CheckID(%q) = %v, want valid", id, err)
		}
	}
	invalid := []string{"", "L-", "L-short", "M-01J9Z6K3Q8", "l-01J9Z6K3Q8", "L-01J9Z6K3Q-", "L-0123456789ABCDEFGHIJ0123456789ABC"}
	for _, id := range invalid {
		if err := CheckID(id); err == nil {
			t.Fatalf("CheckID(%q) succeeded, want invalid", id)
		}
	}
}

func TestCheckTrigger(t *testing.T) {
	for _, trigger := range []string{
		TriggerPRChangesRequested, TriggerPRClosedUnmerged, TriggerApprovalRejected, TriggerBoardRework,
		TriggerVerifyFailed, TriggerPRMerged, TriggerPRReverted, TriggerProductionFailed,
	} {
		if err := CheckTrigger(trigger); err != nil {
			t.Fatalf("CheckTrigger(%q) = %v, want valid", trigger, err)
		}
	}
	for _, trigger := range []string{"", "review", "PR_CHANGES_REQUESTED"} {
		if err := CheckTrigger(trigger); err == nil {
			t.Fatalf("CheckTrigger(%q) succeeded, want invalid", trigger)
		}
	}
}

func TestCheckAuthor(t *testing.T) {
	for _, author := range []string{AuthorLessonTurn, "human:alice", "human:octocat"} {
		if err := CheckAuthor(author); err != nil {
			t.Fatalf("CheckAuthor(%q) = %v, want valid", author, err)
		}
	}
	for _, author := range []string{"", "lesson", "human:", "human:al ice", "human:a\tb", "bot", "human:ghp_" + strings.Repeat("a", 30)} {
		if err := CheckAuthor(author); err == nil {
			t.Fatalf("CheckAuthor(%q) succeeded, want invalid", author)
		}
	}
}

func TestCheckPath(t *testing.T) {
	for _, pattern := range []string{"*.md", "internal/factory/**", "docs/[a-z]*.md", "a/b/c.go"} {
		if err := CheckPath(pattern); err != nil {
			t.Fatalf("CheckPath(%q) = %v, want valid", pattern, err)
		}
	}
	for _, pattern := range []string{"", "/etc/passwd", `internal\factory\*.go`, "..", "a/../b", "C:/x", "a//b", "[bad", "a\nb", "ghp_" + strings.Repeat("a", 30)} {
		if err := CheckPath(pattern); err == nil {
			t.Fatalf("CheckPath(%q) succeeded, want invalid", pattern)
		}
	}
}

func TestCheckRoleAndStage(t *testing.T) {
	roles := map[string]bool{"writer": true}
	if err := CheckRole("writer", roles); err != nil {
		t.Fatalf("CheckRole(writer) = %v, want valid", err)
	}
	if err := CheckRole(RoleLeader, roles); err != nil {
		t.Fatalf("CheckRole(leader) = %v, want leader valid without a member role", err)
	}
	if err := CheckRole("reviewer", roles); err == nil {
		t.Fatal("CheckRole(reviewer) succeeded, want invalid")
	}
	if err := CheckRole("", roles); err == nil {
		t.Fatal("CheckRole(empty) succeeded, want invalid")
	}

	stages := map[string]bool{"development": true, "review": true}
	if err := CheckStage("review", stages); err != nil {
		t.Fatalf("CheckStage(review) = %v, want valid", err)
	}
	for _, stage := range []string{"", "qa"} {
		if err := CheckStage(stage, stages); err == nil {
			t.Fatalf("CheckStage(%q) succeeded, want invalid", stage)
		}
	}
}

func TestCheckSource(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	source := baseLesson().Sources[0]
	if got := CheckSource(0, source, now); len(got) != 0 {
		t.Fatalf("CheckSource(valid) = %v, want none", got)
	}
	if got := CheckSource(0, Source{ReviewID: "1"}, now); len(got) != 3 {
		t.Fatalf("CheckSource(missing run/reviewer/time) = %v, want 3 findings", got)
	}
	// review_url or review_id is required.
	noReview := source
	noReview.ReviewURL = ""
	noReview.ReviewID = ""
	got := CheckSource(2, noReview, now)
	if len(got) != 1 || got[0].Field != "sources[2]" {
		t.Fatalf("CheckSource(no review) = %+v, want sources[2]", got)
	}
}

func TestCheckSourceRejectsMalformedFields(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	valid := baseLesson().Sources[0]
	cases := []struct {
		name      string
		mutate    func(*Source)
		wantField string
		wantRule  string
	}{
		{
			name:      "garbage review_url",
			mutate:    func(s *Source) { s.ReviewURL = "not a url at all" },
			wantField: "sources[0].review_url", wantRule: "url",
		},
		{
			name:      "http github review_url",
			mutate:    func(s *Source) { s.ReviewURL = "http://github.com/agentarchdev/agentarch/pull/1#pullrequestreview-1" },
			wantField: "sources[0].review_url", wantRule: "url",
		},
		{
			name:      "garbage pull_request",
			mutate:    func(s *Source) { s.PullRequest = "not-a-url" },
			wantField: "sources[0].pull_request", wantRule: "url",
		},
		{
			name:      "garbage card_url",
			mutate:    func(s *Source) { s.CardURL = "//example.test/card" },
			wantField: "sources[0].card_url", wantRule: "url",
		},
		{
			name:      "credential in review_url",
			mutate:    func(s *Source) { s.ReviewURL = "https://github.com/org/repo/pull/1?token=" + strings.Repeat("a", 20) },
			wantField: "sources[0].review_url", wantRule: "credential",
		},
		{
			name:      "userinfo in review_url",
			mutate:    func(s *Source) { s.ReviewURL = "https://alice:secret@github.com/org/repo/pull/1" },
			wantField: "sources[0].review_url", wantRule: "url",
		},
		{
			name:      "future reviewed_at",
			mutate:    func(s *Source) { s.ReviewedAt = now.Add(MaxClockSkew + time.Second) },
			wantField: "sources[0].reviewed_at", wantRule: "future",
		},
		{
			name:      "invalid reviewed_by login",
			mutate:    func(s *Source) { s.ReviewedBy = "not a login" },
			wantField: "sources[0].reviewed_by", wantRule: "reviewed_by",
		},
		{
			name:      "credential shaped reviewed_by",
			mutate:    func(s *Source) { s.ReviewedBy = "ghp_" + strings.Repeat("a", 30) },
			wantField: "sources[0].reviewed_by", wantRule: "credential",
		},
		{
			name:      "credential in review_id",
			mutate:    func(s *Source) { s.ReviewID = "ghp_" + strings.Repeat("a", 30) },
			wantField: "sources[0].review_id", wantRule: "credential",
		},
		{
			name:      "control char in run_id",
			mutate:    func(s *Source) { s.RunID = "run-1\tbad" },
			wantField: "sources[0].run_id", wantRule: "control_char",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			source := valid
			tt.mutate(&source)
			got := CheckSource(0, source, now)
			for _, violation := range got {
				if violation.Field == tt.wantField && violation.Rule == tt.wantRule {
					return
				}
			}
			t.Fatalf("CheckSource() = %+v, want field %q rule %q", got, tt.wantField, tt.wantRule)
		})
	}
	// A timestamp inside the clock-skew window is accepted.
	skewed := valid
	skewed.ReviewedAt = now.Add(MaxClockSkew)
	if got := CheckSource(0, skewed, now); len(got) != 0 {
		t.Fatalf("CheckSource(within clock skew) = %+v, want none", got)
	}
}

func TestCheckTimes(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	created := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if got := CheckTimes(created, created.Add(90*24*time.Hour), now); len(got) != 0 {
		t.Fatalf("CheckTimes(valid) = %v, want none", got)
	}
	if got := CheckTimes(created, created.Add(MaxExpiryDays*24*time.Hour), now); len(got) != 0 {
		t.Fatalf("CheckTimes(365 days) = %v, want allowed", got)
	}
	cases := []struct {
		name     string
		created  time.Time
		expires  time.Time
		wantRule string
	}{
		{"missing created", time.Time{}, created, "required"},
		{"missing expires", created, time.Time{}, "required"},
		{"created in future", now.Add(MaxClockSkew + time.Second), now.Add(90 * 24 * time.Hour), "future"},
		{"expires before created", created, created.Add(-time.Hour), "order"},
		{"expires equals created", created, created, "order"},
		{"expires over 365 days", created, created.Add(MaxExpiryDays*24*time.Hour + time.Second), "max_expiry"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got := CheckTimes(tt.created, tt.expires, now)
			if len(got) == 0 || got[0].Rule != tt.wantRule {
				t.Fatalf("CheckTimes() = %+v, want rule %q", got, tt.wantRule)
			}
		})
	}
	// A timestamp inside the clock-skew window loads normally.
	skewed := now.Add(MaxClockSkew)
	if got := CheckTimes(skewed, skewed.Add(90*24*time.Hour), now); len(got) != 0 {
		t.Fatalf("CheckTimes(within clock skew) = %+v, want none", got)
	}
}

func TestCheckSupersedes(t *testing.T) {
	if err := CheckSupersedes("L-01J9Z6K3Q8", ""); err != nil {
		t.Fatalf("CheckSupersedes(empty) = %v, want valid", err)
	}
	if err := CheckSupersedes("L-01J9Z6K3Q8", "L-01J9Z6K3Q9"); err != nil {
		t.Fatalf("CheckSupersedes(other) = %v, want valid", err)
	}
	if err := CheckSupersedes("L-01J9Z6K3Q8", "L-01J9Z6K3Q8"); err == nil {
		t.Fatal("CheckSupersedes(self) succeeded, want invalid")
	}
	if err := CheckSupersedes("L-01J9Z6K3Q8", "not-an-id"); err == nil {
		t.Fatal("CheckSupersedes(bad id) succeeded, want invalid")
	}
}

func TestSupersedesCycles(t *testing.T) {
	if got := SupersedesCycles(map[string]string{"a": "b", "b": ""}); len(got) != 0 {
		t.Fatalf("SupersedesCycles(acyclic) = %v, want none", got)
	}
	cycles := SupersedesCycles(map[string]string{"a": "b", "b": "a"})
	if len(cycles) != 1 || len(cycles[0]) != 3 {
		t.Fatalf("SupersedesCycles(two-node) = %v, want one 3-entry cycle", cycles)
	}
	if cycles[0][0] != "a" || cycles[0][1] != "b" || cycles[0][2] != "a" {
		t.Fatalf("SupersedesCycles() = %v, want a -> b -> a", cycles[0])
	}
	three := SupersedesCycles(map[string]string{"a": "b", "b": "c", "c": "a"})
	if len(three) != 1 || strings.Join(three[0], ">") != "a>b>c>a" {
		t.Fatalf("SupersedesCycles(three-node) = %v, want a>b>c>a", three)
	}
}

func TestExpired(t *testing.T) {
	item := baseLesson()
	before := item.ExpiresAt.Add(-time.Second)
	if item.Expired(before) {
		t.Fatal("Expired() before expires_at = true, want false")
	}
	if !item.Expired(item.ExpiresAt) {
		t.Fatal("Expired() at expires_at = false, want true")
	}
	if !item.Expired(item.ExpiresAt.Add(time.Second)) {
		t.Fatal("Expired() after expires_at = false, want true")
	}
}

func TestRef(t *testing.T) {
	item := baseLesson()
	item.Sources = append(item.Sources, Source{
		RunID: "run-2", ReviewID: "789", ReviewURL: "https://example.test/r/789",
		ReviewedBy: "bob", ReviewedAt: item.CreatedAt,
	})
	ref := item.Ref()
	if ref.ID != item.ID || ref.Digest != "digest" ||
		ref.SourceURL != item.Sources[0].ReviewURL ||
		ref.RunID != "run-1" || ref.ReviewID != "456" || ref.ReviewedBy != "alice" {
		t.Fatalf("Ref() = %+v, want the first source and digest", ref)
	}

	noURL := baseLesson()
	noURL.Sources[0].ReviewURL = ""
	noURL.Sources[0].PullRequest = "https://github.com/agentarchdev/agentarch/pull/1"
	if got := noURL.Ref(); got.SourceURL != noURL.Sources[0].PullRequest {
		t.Fatalf("Ref() fallback = %q, want the pull request URL", got.SourceURL)
	}
	if got := (Lesson{ID: "L-01J9Z6K3Q8"}).Ref(); got.SourceURL != "" || got.ID != "L-01J9Z6K3Q8" {
		t.Fatalf("Ref(no sources) = %+v", got)
	}
}
