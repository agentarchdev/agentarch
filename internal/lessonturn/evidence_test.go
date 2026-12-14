package lessonturn

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/lesson"
	"github.com/agentarchdev/agentarch/internal/prread"
	"github.com/agentarchdev/agentarch/internal/rejection"
	"github.com/agentarchdev/agentarch/internal/runmeta"
)

func evidenceRecord() rejection.Record {
	return rejection.Record{
		ID:            testReviewSignal().RejectionID,
		Workspace:     testWorkspace,
		Source:        rejection.SourcePullRequestReview,
		Trigger:       rejection.TriggerPRChangesRequested,
		Status:        rejection.StatusRecorded,
		RunID:         testRunID,
		ClaimID:       "claim-1",
		Stage:         "development",
		Role:          "writer",
		Card:          "https://github.com/agentarchdev/agentarch/issues/1",
		PullRequest:   "https://github.com/agentarchdev/agentarch/pull/123",
		ReviewID:      testReviewID,
		ReviewURL:     "https://github.com/agentarchdev/agentarch/pull/123#pullrequestreview-456",
		DeliveryID:    "delivery-1",
		ReviewedBy:    "alice",
		ReviewedAt:    time.Date(2026, 12, 13, 15, 20, 0, 0, time.UTC),
		Reason:        "The loader test only covers the happy path.",
		ReasonPresent: true,
		CreatedAt:     testNow,
	}
}

type evidenceFixture struct {
	acts   *Activities
	meta   *fakeRunMeta
	fac    *fakeFactory
	pr     *fakePR
	cards  *fakeCards
	record rejection.Record
	snap   factory.Snapshot
}

func newEvidenceFixture(t *testing.T) *evidenceFixture {
	t.Helper()
	record := evidenceRecord()
	meta := testMeta(testConfigVer)
	snap := testSnapshot(testConfigVer)
	metaStore := newFakeRunMeta(meta)
	factoryStore := newFakeFactory(snap)
	pr := newFakePR()
	cards := &fakeCards{}
	acts := &Activities{
		RunMeta: metaStore,
		Factory: factoryStore,
		PRRead:  pr,
		Cards:   cardResolverFor(cards, nil),
		Now:     func() time.Time { return testNow },
	}
	return &evidenceFixture{
		acts: acts, meta: metaStore, fac: factoryStore, pr: pr, cards: cards,
		record: record, snap: snap,
	}
}

func TestAssembleEvidenceBuildsBoundedCanonicalBundle(t *testing.T) {
	f := newEvidenceFixture(t)
	f.cards.card = board.Card{
		Title: strings.Repeat("T", 300),
		Body:  strings.Repeat("B", 5000),
		URL:   "https://github.com/agentarchdev/agentarch/issues/1",
	}
	meta := testMeta(testConfigVer)
	meta.PlanSummary = strings.Repeat("P", 1000)
	meta.TaskTitles = []string{strings.Repeat("K", 200)}
	f.meta.records[testRunID] = meta
	snap := testSnapshot(testConfigVer)
	agent := snap.Agents["coder"]
	agent.Instructions = strings.Repeat("I", 5000)
	snap.Agents["coder"] = agent
	f.fac.snapshots[testWorkspace+"@"+testConfigVer] = snap

	result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
		RejectionID: f.record.ID,
		Record:      f.record,
	})
	if err != nil {
		t.Fatalf("AssembleEvidence() error: %v", err)
	}
	if result.Status != rejection.StatusRecorded || !strings.HasPrefix(result.Digest, "sha256:") {
		t.Fatalf("result status/digest = %q / %q", result.Status, result.Digest)
	}
	bundle := result.Bundle
	if bundle.Rejection.ID != f.record.ID || bundle.Rejection.EvidenceDigest != "" {
		t.Fatalf("bundle rejection = %+v", bundle.Rejection)
	}
	if !bundle.Card.Present || !bundle.Card.Untrusted || bundle.Card.UntrustedNote != CardBodyUntrustedNotice {
		t.Fatalf("card evidence = %+v, want untrusted present", bundle.Card)
	}
	if got := utf8.RuneCountInString(bundle.Card.Title); got != MaxCardTitleChars || !bundle.Card.TitleTruncated {
		t.Fatalf("card title length = %d truncated=%v, want %d/true", got, bundle.Card.TitleTruncated, MaxCardTitleChars)
	}
	if got := utf8.RuneCountInString(bundle.Card.Body); got != MaxCardBodyChars || !bundle.Card.BodyTruncated {
		t.Fatalf("card body length = %d truncated=%v, want %d/true", got, bundle.Card.BodyTruncated, MaxCardBodyChars)
	}
	if bundle.Card.URL != "https://github.com/agentarchdev/agentarch/issues/1" || result.CardURL != bundle.Card.URL {
		t.Fatalf("card url = %q / result %q", bundle.Card.URL, result.CardURL)
	}
	if bundle.Config.Workspace != testWorkspace || bundle.Config.Agent != "coder" ||
		bundle.Config.Role != "writer" || bundle.Config.Stage != "development" ||
		bundle.Config.Model != "pinned-model" || bundle.Config.ConfigVersion != testConfigVer ||
		bundle.Config.SquadLeader != "lead" {
		t.Fatalf("config evidence = %+v", bundle.Config)
	}
	if got := utf8.RuneCountInString(bundle.Config.Instructions); got > MaxInstructionChars || got == 0 {
		t.Fatalf("instructions length = %d, want 1..%d", got, MaxInstructionChars)
	}
	if len(bundle.Config.SquadRoles) != 2 || bundle.Config.SquadRoles[0] != "reviewer" || bundle.Config.SquadRoles[1] != "writer" {
		t.Fatalf("squad roles = %v, want sorted unique [reviewer writer]", bundle.Config.SquadRoles)
	}
	if len(bundle.Config.SquadStages) != 2 || bundle.Config.SquadStages[0] != "development" || bundle.Config.SquadStages[1] != "review" {
		t.Fatalf("squad stages = %v, want sorted unique [development review]", bundle.Config.SquadStages)
	}
	if result.Context.Workspace != testWorkspace || result.Context.Trigger != rejection.TriggerPRChangesRequested ||
		len(result.Context.Roles) != 2 || len(result.Context.Stages) != 2 ||
		result.Context.Stages[0] != "development" || result.Context.Stages[1] != "review" {
		t.Fatalf("validation context = %+v, want pinned trigger, roles and stages", result.Context)
	}
	if bundle.Config.Policy == nil || bundle.Config.Policy.BudgetUSD == nil {
		t.Fatalf("policy = %+v, want pinned policy block", bundle.Config.Policy)
	}
	if utf8.RuneCountInString(bundle.Plan.PlanSummary) > runmeta.MaxPlanSummaryChars {
		t.Fatalf("plan summary length = %d, want <= %d",
			utf8.RuneCountInString(bundle.Plan.PlanSummary), runmeta.MaxPlanSummaryChars)
	}
	if len(bundle.Plan.TaskTitles) != 1 || utf8.RuneCountInString(bundle.Plan.TaskTitles[0]) > runmeta.MaxTaskTitleChars {
		t.Fatalf("task titles = %v", bundle.Plan.TaskTitles)
	}
	if bundle.Plan.BriefDigest != "sha256:brief" || bundle.Plan.TurnReason != "reviewer requested changes" {
		t.Fatalf("plan context = %+v", bundle.Plan)
	}
	if bundle.Change.Summary == "" || bundle.Change.Digest != prread.Digest(bundle.Change.Summary) {
		t.Fatalf("change evidence = %+v", bundle.Change)
	}
	if bundle.Spend.Model != "run-model" || bundle.Spend.BudgetUSD != 2.5 {
		t.Fatalf("spend evidence = %+v", bundle.Spend)
	}
	if len(f.fac.versions()) != 1 || f.fac.versions()[0] != testWorkspace+"@"+testConfigVer {
		t.Fatalf("pinned versions requested = %v", f.fac.versions())
	}
	if len(f.cards.refs) != 1 || f.cards.refs[0] != (board.ItemRef{Board: "7", Item: "PVTI_1"}) {
		t.Fatalf("card refs read = %+v", f.cards.refs)
	}
	if len(f.cards.workspaces) != 1 || f.cards.workspaces[0] != testWorkspace {
		t.Fatalf("card workspaces resolved = %v", f.cards.workspaces)
	}
	wantDigest, err := EvidenceDigest(bundle)
	if err != nil {
		t.Fatalf("EvidenceDigest() error: %v", err)
	}
	if result.Digest != wantDigest {
		t.Fatalf("digest = %q, want re-computed %q", result.Digest, wantDigest)
	}
	canonical, err := CanonicalBundle(bundle)
	if err != nil {
		t.Fatalf("CanonicalBundle() error: %v", err)
	}
	if strings.Contains(string(canonical), `\u003c`) {
		t.Fatalf("canonical bundle HTML-escaped text: %s", canonical)
	}
}

func TestAssembleEvidencePinnedConfigMissingNeverFallsBack(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*evidenceFixture)
	}{
		{"snapshot missing", func(f *evidenceFixture) { f.fac.snapshots = map[string]factory.Snapshot{} }},
		{"snapshot version mismatch", func(f *evidenceFixture) {
			snap := testSnapshot(testConfigVer)
			snap.Version = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
			f.fac.snapshots[testWorkspace+"@"+testConfigVer] = snap
		}},
		{"snapshot workspace mismatch", func(f *evidenceFixture) {
			snap := testSnapshot(testConfigVer)
			snap.Workspace = "other-ws"
			f.fac.snapshots[testWorkspace+"@"+testConfigVer] = snap
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newEvidenceFixture(t)
			tt.mutate(f)
			result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
				RejectionID: f.record.ID, Record: f.record,
			})
			if err != nil {
				t.Fatalf("AssembleEvidence() error: %v", err)
			}
			if result.Status != rejection.StatusPinnedConfigMissing {
				t.Fatalf("status = %q, want pinned_config_missing", result.Status)
			}
			if result.Digest != "" || result.Bundle.Rejection.ID != "" {
				t.Fatalf("pinned_config_missing fabricated evidence: %+v", result)
			}
			if f.pr.called("DiffSummary") || len(f.cards.refs) != 0 {
				t.Fatalf("pinned_config_missing continued to card/diff: pr=%v cards=%d",
					f.pr.calls, len(f.cards.refs))
			}
			if len(f.fac.versions()) != 1 || f.fac.versions()[0] != testWorkspace+"@"+testConfigVer {
				t.Fatalf("pinned versions = %v", f.fac.versions())
			}
		})
	}
}

func TestAssembleEvidenceCardHandling(t *testing.T) {
	t.Run("no card reference records a present=false card", func(t *testing.T) {
		f := newEvidenceFixture(t)
		meta := testMeta(testConfigVer)
		meta.CardProvider = ""
		meta.CardProject = ""
		meta.CardItem = ""
		meta.CardURL = ""
		f.meta.records[testRunID] = meta
		f.acts.Cards = nil
		result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
			RejectionID: f.record.ID, Record: f.record,
		})
		if err != nil {
			t.Fatalf("AssembleEvidence() error: %v", err)
		}
		if result.Status != rejection.StatusRecorded {
			t.Fatalf("status = %q, want recorded", result.Status)
		}
		if result.Bundle.Card.Present || result.Bundle.Card.Title != "" || result.Bundle.Card.Body != "" {
			t.Fatalf("card evidence = %+v, want absent", result.Bundle.Card)
		}
	})

	t.Run("resolved card URL fills the rejection record context", func(t *testing.T) {
		f := newEvidenceFixture(t)
		meta := testMeta(testConfigVer)
		meta.CardURL = ""
		f.meta.records[testRunID] = meta
		record := f.record
		record.Card = ""
		f.cards.card = board.Card{
			Title: "Card", Body: "Body",
			URL: "https://github.com/agentarchdev/agentarch/issues/42",
		}
		result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
			RejectionID: record.ID, Record: record,
		})
		if err != nil {
			t.Fatalf("AssembleEvidence() error: %v", err)
		}
		if result.Status != rejection.StatusRecorded {
			t.Fatalf("status = %q, want recorded", result.Status)
		}
		if result.Bundle.Rejection.Card != f.cards.card.URL || result.CardURL != f.cards.card.URL {
			t.Fatalf("bundle rejection card = %q / result card %q, want %q",
				result.Bundle.Rejection.Card, result.CardURL, f.cards.card.URL)
		}
	})

	t.Run("card read failure is evidence_unavailable", func(t *testing.T) {
		f := newEvidenceFixture(t)
		f.cards.err = errors.New("github graphql unavailable")
		result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
			RejectionID: f.record.ID, Record: f.record,
		})
		if err != nil {
			t.Fatalf("AssembleEvidence() error: %v", err)
		}
		if result.Status != rejection.StatusEvidenceUnavailable || result.Digest != "" {
			t.Fatalf("result = %+v, want evidence_unavailable without digest", result)
		}
		if f.pr.called("DiffSummary") {
			t.Fatal("card read failure continued to the diff")
		}
	})

	t.Run("unsupported card provider is conservative", func(t *testing.T) {
		f := newEvidenceFixture(t)
		meta := testMeta(testConfigVer)
		meta.CardProvider = "linear"
		f.meta.records[testRunID] = meta
		result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
			RejectionID: f.record.ID, Record: f.record,
		})
		if err != nil {
			t.Fatalf("AssembleEvidence() error: %v", err)
		}
		if result.Status != rejection.StatusEvidenceUnavailable {
			t.Fatalf("status = %q, want evidence_unavailable", result.Status)
		}
	})
}

func TestAssembleEvidenceRedactsAndBoundsDiff(t *testing.T) {
	f := newEvidenceFixture(t)
	secret := "ghp_" + strings.Repeat("a", 36)
	files := []prread.File{
		{Filename: ".github/workflows/ci.yml", Status: "modified", Patch: "+WORKFLOW_ONLY_TEXT"},
		{Filename: ".github/actions/custom/action.yml", Status: "added", Patch: "+ACTION_ONLY_TEXT"},
		{Filename: ".env", Status: "modified", Patch: "+ENV_ONLY_TEXT"},
		{Filename: "certs/server.pem", Status: "added", Patch: "+CERT_ONLY_TEXT"},
		{Filename: "internal/main.go", Status: "modified", Additions: 2, Patch: "+const token = \"" + secret + "\"\n+func main() {}"},
		{Filename: "go.sum", Status: "modified", Additions: 1, Patch: "+LOCKFILE_BODY_TEXT"},
		{Filename: "assets/logo.png", Status: "added", Patch: "GIT binary patch\nBINARY_BODY_TEXT"},
	}
	f.pr.diff = prread.BuildDiffSummary(files)
	result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
		RejectionID: f.record.ID, Record: f.record,
	})
	if err != nil {
		t.Fatalf("AssembleEvidence() error: %v", err)
	}
	summary := result.Bundle.Change.Summary
	for _, excluded := range []string{
		"WORKFLOW_ONLY_TEXT", "ACTION_ONLY_TEXT", "ENV_ONLY_TEXT", "CERT_ONLY_TEXT",
		"LOCKFILE_BODY_TEXT", "BINARY_BODY_TEXT", secret,
	} {
		if strings.Contains(summary, excluded) {
			t.Fatalf("diff summary contains excluded/raw text %q:\n%s", excluded, summary)
		}
	}
	for _, included := range []string{
		"internal/main.go", "[redacted]", "go.sum", "lockfile body omitted",
		".github/workflows/ci.yml", "content omitted: excluded path",
		"assets/logo.png", "binary patch omitted",
	} {
		if !strings.Contains(summary, included) {
			t.Fatalf("diff summary lacks %q:\n%s", included, summary)
		}
	}
	if result.Bundle.Change.Digest != prread.Digest(summary) {
		t.Fatalf("change digest = %q, want digest of summary", result.Bundle.Change.Digest)
	}

	// A fake reader that ignores the prread bound cannot widen the bundle.
	f2 := newEvidenceFixture(t)
	f2.pr.diff = strings.Repeat("á", 20000)
	result2, err := f2.acts.AssembleEvidence(context.Background(), EvidenceRequest{
		RejectionID: f2.record.ID, Record: f2.record,
	})
	if err != nil {
		t.Fatalf("AssembleEvidence(oversize) error: %v", err)
	}
	bounded := result2.Bundle.Change.Summary
	if len(bounded) > prread.MaxDiffSummaryBytes {
		t.Fatalf("diff summary = %d bytes, want <= %d", len(bounded), prread.MaxDiffSummaryBytes)
	}
	if !strings.HasSuffix(bounded, prread.DiffTruncatedMarker) || !result2.Bundle.Change.Truncated {
		t.Fatalf("oversize diff not marked truncated: truncated=%v tail=%q",
			result2.Bundle.Change.Truncated, bounded[max(0, len(bounded)-80):])
	}
	if !utf8.ValidString(bounded) {
		t.Fatal("bounded diff summary split a UTF-8 sequence")
	}
}

func TestAssembleEvidenceRedactsFreeTextSecrets(t *testing.T) {
	f := newEvidenceFixture(t)
	secret := "ghp_" + strings.Repeat("a", 36)
	f.cards.card = board.Card{Title: "title " + secret, Body: "body " + secret, URL: "https://example.invalid/card"}
	snap := testSnapshot(testConfigVer)
	agent := snap.Agents["coder"]
	agent.Instructions = "instructions " + secret
	snap.Agents["coder"] = agent
	f.fac.snapshots[testWorkspace+"@"+testConfigVer] = snap
	meta := testMeta(testConfigVer)
	meta.PlanSummary = "plan " + secret
	meta.TaskTitles = []string{"task " + secret}
	meta.TurnReason = "reason " + secret
	f.meta.records[testRunID] = meta

	result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
		RejectionID: f.record.ID, Record: f.record,
	})
	if err != nil {
		t.Fatalf("AssembleEvidence() error: %v", err)
	}
	if result.Status != rejection.StatusRecorded {
		t.Fatalf("status = %q, want recorded", result.Status)
	}
	canonical, err := CanonicalBundle(result.Bundle)
	if err != nil {
		t.Fatalf("CanonicalBundle() error: %v", err)
	}
	raw := string(canonical)
	if strings.Contains(raw, secret) {
		t.Fatalf("canonical bundle leaked a credential shape: %s", raw)
	}
	if !strings.Contains(raw, "[redacted]") {
		t.Fatalf("canonical bundle did not mark redacted text: %s", raw)
	}
}

func TestAssembleEvidenceBoundsActiveLessons(t *testing.T) {
	f := newEvidenceFixture(t)
	snap := testSnapshot(testConfigVer)
	expired := activeLessonForTest("L-EXPIRED0001", "expired lesson", testNow.Add(-time.Hour))
	superseded := activeLessonForTest("L-SUPERSEDED1", "superseded lesson", testNow.Add(24*time.Hour))
	first := activeLessonForTest("L-ACTIVE0001", strings.Repeat("one ", 1300), testNow.Add(24*time.Hour))
	second := activeLessonForTest("L-ACTIVE0002", strings.Repeat("two ", 1300), testNow.Add(24*time.Hour))
	replacement := activeLessonForTest("L-ACTIVE0003", "replacement lesson", testNow.Add(24*time.Hour))
	replacement.Supersedes = superseded.ID
	snap.Lessons = []lesson.Lesson{expired, superseded, first, second, replacement}
	f.fac.snapshots[testWorkspace+"@"+testConfigVer] = snap

	result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
		RejectionID: f.record.ID, Record: f.record,
	})
	if err != nil {
		t.Fatalf("AssembleEvidence() error: %v", err)
	}
	if result.Status != rejection.StatusRecorded {
		t.Fatalf("status = %q, want recorded", result.Status)
	}
	seen := map[string]bool{}
	total := 0
	for _, item := range result.Bundle.ExistingLessons {
		seen[item.ID] = true
		total += utf8.RuneCountInString(item.ID) + utf8.RuneCountInString(item.Text)
	}
	if seen[expired.ID] {
		t.Fatalf("expired lesson %s was included", expired.ID)
	}
	if seen[superseded.ID] {
		t.Fatalf("superseded lesson %s was included", superseded.ID)
	}
	if !seen[first.ID] {
		t.Fatalf("active lesson %s missing from bundle: %+v", first.ID, result.Bundle.ExistingLessons)
	}
	if total > MaxExistingLessonChars {
		t.Fatalf("active lesson budget = %d chars, want <= %d", total, MaxExistingLessonChars)
	}
	if !result.Bundle.LessonsOmitted {
		t.Fatal("oversize active lesson list was not marked omitted")
	}
}

func TestAssembleEvidenceDigestIsSensitiveToIncludedFields(t *testing.T) {
	f := newEvidenceFixture(t)
	snap := testSnapshot(testConfigVer)
	snap.Lessons = append(snap.Lessons, activeLessonForTest("L-ACTIVE0001", "A useful lesson.", testNow.Add(24*time.Hour)))
	f.fac.snapshots[testWorkspace+"@"+testConfigVer] = snap
	result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
		RejectionID: f.record.ID, Record: f.record,
	})
	if err != nil {
		t.Fatalf("AssembleEvidence() error: %v", err)
	}
	base := result.Bundle
	baseDigest, err := EvidenceDigest(base)
	if err != nil {
		t.Fatalf("EvidenceDigest() error: %v", err)
	}
	clone := func() EvidenceBundle {
		raw, err := json.Marshal(base)
		if err != nil {
			t.Fatalf("marshal bundle: %v", err)
		}
		var out EvidenceBundle
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal bundle: %v", err)
		}
		return out
	}
	cases := map[string]func(*EvidenceBundle){
		"rejection reason":      func(b *EvidenceBundle) { b.Rejection.Reason += " changed" },
		"rejection reviewed_by": func(b *EvidenceBundle) { b.Rejection.ReviewedBy = "bob" },
		"rejection stage":       func(b *EvidenceBundle) { b.Rejection.Stage = "review" },
		"card present":          func(b *EvidenceBundle) { b.Card.Present = !b.Card.Present },
		"card untrusted":        func(b *EvidenceBundle) { b.Card.Untrusted = !b.Card.Untrusted },
		"card title":            func(b *EvidenceBundle) { b.Card.Title += "x" },
		"card body":             func(b *EvidenceBundle) { b.Card.Body += "x" },
		"card url":              func(b *EvidenceBundle) { b.Card.URL += "/changed" },
		"card title truncation": func(b *EvidenceBundle) { b.Card.TitleTruncated = !b.Card.TitleTruncated },
		"card body truncation":  func(b *EvidenceBundle) { b.Card.BodyTruncated = !b.Card.BodyTruncated },
		"config workspace":      func(b *EvidenceBundle) { b.Config.Workspace = "other" },
		"config agent":          func(b *EvidenceBundle) { b.Config.Agent = "other" },
		"config role":           func(b *EvidenceBundle) { b.Config.Role = "reviewer" },
		"config stage":          func(b *EvidenceBundle) { b.Config.Stage = "review" },
		"config model":          func(b *EvidenceBundle) { b.Config.Model = "other-model" },
		"config version":        func(b *EvidenceBundle) { b.Config.ConfigVersion = "other-version" },
		"config instructions":   func(b *EvidenceBundle) { b.Config.Instructions += "x" },
		"config squad leader":   func(b *EvidenceBundle) { b.Config.SquadLeader = "other" },
		"config squad roles": func(b *EvidenceBundle) {
			b.Config.SquadRoles = append(b.Config.SquadRoles, "extra")
		},
		"config squad stages": func(b *EvidenceBundle) {
			b.Config.SquadStages = append(b.Config.SquadStages, "extra")
		},
		"config policy": func(b *EvidenceBundle) {
			b.Config.Policy = nil
		},
		"plan summary":     func(b *EvidenceBundle) { b.Plan.PlanSummary += "x" },
		"plan task titles": func(b *EvidenceBundle) { b.Plan.TaskTitles = append(b.Plan.TaskTitles, "extra") },
		"plan brief":       func(b *EvidenceBundle) { b.Plan.BriefDigest = "sha256:other" },
		"plan turn reason": func(b *EvidenceBundle) { b.Plan.TurnReason += "x" },
		"change summary":   func(b *EvidenceBundle) { b.Change.Summary += "x" },
		"change digest":    func(b *EvidenceBundle) { b.Change.Digest = "sha256:other" },
		"change truncated": func(b *EvidenceBundle) { b.Change.Truncated = !b.Change.Truncated },
		"lessons id":       func(b *EvidenceBundle) { b.ExistingLessons[0].ID = "L-OTHER00001" },
		"lessons role":     func(b *EvidenceBundle) { b.ExistingLessons[0].Role = "reviewer" },
		"lessons trigger":  func(b *EvidenceBundle) { b.ExistingLessons[0].Trigger = "pr_closed_unmerged" },
		"lessons text":     func(b *EvidenceBundle) { b.ExistingLessons[0].Text += "x" },
		"lessons digest":   func(b *EvidenceBundle) { b.ExistingLessons[0].Digest = "sha256:other" },
		"lessons omitted":  func(b *EvidenceBundle) { b.LessonsOmitted = !b.LessonsOmitted },
		"spend model":      func(b *EvidenceBundle) { b.Spend.Model = "other-model" },
		"spend budget":     func(b *EvidenceBundle) { b.Spend.BudgetUSD += 1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			b := clone()
			mutate(&b)
			got, err := EvidenceDigest(b)
			if err != nil {
				t.Fatalf("EvidenceDigest() error: %v", err)
			}
			if got == baseDigest {
				t.Fatalf("digest did not change when %s changed", name)
			}
		})
	}
}

func TestAssembleEvidenceDigestTracksSourceChanges(t *testing.T) {
	compute := func(t *testing.T, mutate func(*evidenceFixture, *runmeta.Record, *factory.Snapshot)) string {
		t.Helper()
		f := newEvidenceFixture(t)
		meta := testMeta(testConfigVer)
		snap := testSnapshot(testConfigVer)
		snap.Lessons = append(snap.Lessons, activeLessonForTest("L-ACTIVE0001", "A useful lesson.", testNow.Add(24*time.Hour)))
		if mutate != nil {
			mutate(f, &meta, &snap)
		}
		f.meta.records[testRunID] = meta
		f.fac.snapshots[testWorkspace+"@"+testConfigVer] = snap
		result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
			RejectionID: f.record.ID, Record: f.record,
		})
		if err != nil {
			t.Fatalf("AssembleEvidence() error: %v", err)
		}
		if result.Status != rejection.StatusRecorded {
			t.Fatalf("status = %q, want recorded", result.Status)
		}
		return result.Digest
	}
	base := compute(t, nil)
	for name, mutate := range map[string]func(*evidenceFixture, *runmeta.Record, *factory.Snapshot){
		"card body": func(f *evidenceFixture, _ *runmeta.Record, _ *factory.Snapshot) {
			f.cards.card = board.Card{Title: "t", Body: "changed card body", URL: "https://example.invalid/card"}
		},
		"diff": func(f *evidenceFixture, _ *runmeta.Record, _ *factory.Snapshot) {
			f.pr.diff = "modified other.go (+1 -0)\n+changed\n"
		},
		"plan": func(_ *evidenceFixture, meta *runmeta.Record, _ *factory.Snapshot) {
			meta.PlanSummary = "A different plan summary."
		},
		"run model": func(_ *evidenceFixture, meta *runmeta.Record, _ *factory.Snapshot) {
			meta.Model = "another-run-model"
		},
		"budget": func(_ *evidenceFixture, meta *runmeta.Record, _ *factory.Snapshot) {
			meta.BudgetUSD = 9.5
		},
		"lesson": func(_ *evidenceFixture, _ *runmeta.Record, snap *factory.Snapshot) {
			snap.Lessons[0].Text = "A different lesson."
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := compute(t, mutate); got == base {
				t.Fatalf("digest did not change when %s changed", name)
			}
		})
	}
}

func TestAssembleEvidenceReadFailuresAreConservative(t *testing.T) {
	t.Run("missing run metadata", func(t *testing.T) {
		f := newEvidenceFixture(t)
		f.meta.records = map[string]runmeta.Record{}
		result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
			RejectionID: f.record.ID, Record: f.record,
		})
		if err != nil {
			t.Fatalf("AssembleEvidence() error: %v", err)
		}
		if result.Status != rejection.StatusEvidenceUnavailable || result.Digest != "" {
			t.Fatalf("result = %+v, want evidence_unavailable", result)
		}
	})

	t.Run("metadata workspace mismatch", func(t *testing.T) {
		f := newEvidenceFixture(t)
		meta := testMeta(testConfigVer)
		meta.Workspace = "other-ws"
		f.meta.records[testRunID] = meta
		result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
			RejectionID: f.record.ID, Record: f.record,
		})
		if err != nil {
			t.Fatalf("AssembleEvidence() error: %v", err)
		}
		if result.Status != rejection.StatusEvidenceUnavailable {
			t.Fatalf("status = %q, want evidence_unavailable", result.Status)
		}
	})

	t.Run("pinned snapshot read error", func(t *testing.T) {
		f := newEvidenceFixture(t)
		f.fac.err = errors.New("apiserver down")
		result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
			RejectionID: f.record.ID, Record: f.record,
		})
		if err != nil {
			t.Fatalf("AssembleEvidence() error: %v", err)
		}
		if result.Status != rejection.StatusEvidenceUnavailable {
			t.Fatalf("status = %q, want evidence_unavailable", result.Status)
		}
	})

	t.Run("agent missing from pinned snapshot", func(t *testing.T) {
		f := newEvidenceFixture(t)
		snap := testSnapshot(testConfigVer)
		snap.Agents = map[string]factory.SnapshotAgent{}
		f.fac.snapshots[testWorkspace+"@"+testConfigVer] = snap
		result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
			RejectionID: f.record.ID, Record: f.record,
		})
		if err != nil {
			t.Fatalf("AssembleEvidence() error: %v", err)
		}
		if result.Status != rejection.StatusEvidenceUnavailable {
			t.Fatalf("status = %q, want evidence_unavailable", result.Status)
		}
	})

	t.Run("diff read error", func(t *testing.T) {
		f := newEvidenceFixture(t)
		f.pr.diffErr = errors.New("prread: GET /files: HTTP 403")
		result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
			RejectionID: f.record.ID, Record: f.record,
		})
		if err != nil {
			t.Fatalf("AssembleEvidence() error: %v", err)
		}
		if result.Status != rejection.StatusEvidenceUnavailable {
			t.Fatalf("status = %q, want evidence_unavailable", result.Status)
		}
	})
}

func TestAssembleEvidenceMarksTruncatedFromRealPrreadSummary(t *testing.T) {
	f := newEvidenceFixture(t)
	files := []prread.File{
		{
			Filename:  "internal/big.go",
			Status:    "modified",
			Additions: 5000,
			Patch:     strings.Repeat("+line of code\n", 5000),
		},
	}
	summary := prread.BuildDiffSummary(files)
	if len(summary) > prread.MaxDiffSummaryBytes || !strings.HasSuffix(summary, prread.DiffTruncatedMarker) {
		t.Fatalf("prread.BuildDiffSummary did not produce a bounded marked summary: len=%d tail=%q",
			len(summary), summary[max(0, len(summary)-80):])
	}
	f.pr.diff = summary

	result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
		RejectionID: f.record.ID, Record: f.record,
	})
	if err != nil {
		t.Fatalf("AssembleEvidence() error: %v", err)
	}
	if result.Status != rejection.StatusRecorded {
		t.Fatalf("status = %q, want recorded", result.Status)
	}
	if !result.Bundle.Change.Truncated {
		t.Fatalf("bundle change truncated = false, want true for a marked prread summary")
	}
	if !strings.HasSuffix(result.Bundle.Change.Summary, prread.DiffTruncatedMarker) {
		t.Fatalf("summary lost the truncation marker: %q",
			result.Bundle.Change.Summary[max(0, len(result.Bundle.Change.Summary)-80):])
	}
	if len(result.Bundle.Change.Summary) > prread.MaxDiffSummaryBytes {
		t.Fatalf("summary length = %d, want <= %d", len(result.Bundle.Change.Summary), prread.MaxDiffSummaryBytes)
	}
}

func TestAssembleEvidenceRedactsAndBoundsCardURL(t *testing.T) {
	secret := "ghp_" + strings.Repeat("a", 36)

	t.Run("credential-shaped card URL", func(t *testing.T) {
		f := newEvidenceFixture(t)
		meta := testMeta(testConfigVer)
		meta.CardURL = ""
		f.meta.records[testRunID] = meta
		f.cards.card = board.Card{
			Title: "Card", Body: "Body",
			URL: "https://github.com/agentarchdev/agentarch/issues/1?token=" + secret,
		}
		result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
			RejectionID: f.record.ID, Record: f.record,
		})
		if err != nil {
			t.Fatalf("AssembleEvidence() error: %v", err)
		}
		if result.Status != rejection.StatusRecorded {
			t.Fatalf("status = %q, want recorded", result.Status)
		}
		canonical, err := CanonicalBundle(result.Bundle)
		if err != nil {
			t.Fatalf("CanonicalBundle() error: %v", err)
		}
		raw := string(canonical)
		if strings.Contains(raw, secret) || strings.Contains(result.CardURL, secret) {
			t.Fatalf("card URL credential leaked: result=%q canonical=%s", result.CardURL, raw)
		}
		if !strings.Contains(result.Bundle.Card.URL, "[redacted]") || result.Bundle.Card.URL != result.CardURL {
			t.Fatalf("card URL = %q / result %q, want redacted and consistent", result.Bundle.Card.URL, result.CardURL)
		}
		if result.Bundle.Rejection.Card != result.CardURL {
			t.Fatalf("bundle rejection card = %q, want %q", result.Bundle.Rejection.Card, result.CardURL)
		}
		record := f.record
		record.Card = result.Bundle.Rejection.Card
		if err := record.Validate(); err != nil {
			t.Fatalf("record with resolved card URL is invalid: %v", err)
		}
	})

	t.Run("oversized card URL is bounded to the record URL limit", func(t *testing.T) {
		f := newEvidenceFixture(t)
		meta := testMeta(testConfigVer)
		meta.CardURL = ""
		f.meta.records[testRunID] = meta
		f.cards.card = board.Card{
			Title: "Card", Body: "Body",
			URL: "https://example.invalid/cards/" + strings.Repeat("x", 2000),
		}
		result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
			RejectionID: f.record.ID, Record: f.record,
		})
		if err != nil {
			t.Fatalf("AssembleEvidence() error: %v", err)
		}
		if result.Status != rejection.StatusRecorded {
			t.Fatalf("status = %q, want recorded", result.Status)
		}
		if got := utf8.RuneCountInString(result.Bundle.Card.URL); got > maxRecordURLChars {
			t.Fatalf("card URL length = %d, want <= %d", got, maxRecordURLChars)
		}
		if result.Bundle.Card.URL != result.CardURL || result.Bundle.Rejection.Card != result.CardURL {
			t.Fatalf("card URL inconsistent: card=%q result=%q rejection=%q",
				result.Bundle.Card.URL, result.CardURL, result.Bundle.Rejection.Card)
		}
		record := f.record
		record.Card = result.Bundle.Rejection.Card
		if err := record.Validate(); err != nil {
			t.Fatalf("record with bounded card URL is invalid: %v", err)
		}
	})

	t.Run("metadata card URL is redacted when no card reader is available", func(t *testing.T) {
		f := newEvidenceFixture(t)
		meta := testMeta(testConfigVer)
		meta.CardProvider = ""
		meta.CardProject = ""
		meta.CardItem = ""
		meta.CardURL = "https://github.com/agentarchdev/agentarch/issues/1?token=" + secret
		f.meta.records[testRunID] = meta
		f.acts.Cards = nil
		result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
			RejectionID: f.record.ID, Record: f.record,
		})
		if err != nil {
			t.Fatalf("AssembleEvidence() error: %v", err)
		}
		if result.Status != rejection.StatusRecorded {
			t.Fatalf("status = %q, want recorded", result.Status)
		}
		canonical, err := CanonicalBundle(result.Bundle)
		if err != nil {
			t.Fatalf("CanonicalBundle() error: %v", err)
		}
		if strings.Contains(string(canonical), secret) || strings.Contains(result.CardURL, secret) {
			t.Fatalf("metadata card URL credential leaked: result=%q canonical=%s", result.CardURL, canonical)
		}
		if !strings.Contains(result.Bundle.Card.URL, "[redacted]") {
			t.Fatalf("metadata card URL was not redacted: %q", result.Bundle.Card.URL)
		}
	})
}

func TestAssembleEvidencePartialCardReferenceIsConservative(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*runmeta.Record)
	}{
		{"project without item", func(r *runmeta.Record) {
			r.CardProvider = "github"
			r.CardProject = "7"
			r.CardItem = ""
		}},
		{"item without project", func(r *runmeta.Record) {
			r.CardProvider = "github"
			r.CardProject = ""
			r.CardItem = "PVTI_1"
		}},
		{"provider without refs", func(r *runmeta.Record) {
			r.CardProvider = "github"
			r.CardProject = ""
			r.CardItem = ""
		}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			f := newEvidenceFixture(t)
			meta := testMeta(testConfigVer)
			meta.CardURL = ""
			tt.mutate(&meta)
			f.meta.records[testRunID] = meta
			result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
				RejectionID: f.record.ID, Record: f.record,
			})
			if err != nil {
				t.Fatalf("AssembleEvidence() error: %v", err)
			}
			if result.Status != rejection.StatusEvidenceUnavailable || result.Digest != "" {
				t.Fatalf("result = %+v, want evidence_unavailable without digest", result)
			}
			if len(f.cards.refs) != 0 {
				t.Fatalf("malformed card reference called CardReader: %+v", f.cards.refs)
			}
			if f.pr.called("DiffSummary") {
				t.Fatal("malformed card reference continued to the diff")
			}
		})
	}
}

func TestAssembleEvidenceMarkerLiteralInSmallPatchIsNotTruncated(t *testing.T) {
	f := newEvidenceFixture(t)
	summary := prread.BuildDiffSummary([]prread.File{
		{
			Filename:  "internal/example.go",
			Status:    "modified",
			Additions: 1,
			Patch:     "+const marker = \"" + prread.DiffTruncatedMarker + "\"\n",
		},
	})
	if !strings.Contains(summary, prread.DiffTruncatedMarker) {
		t.Fatalf("test fixture summary lacks the marker literal: %q", summary)
	}
	if strings.HasSuffix(summary, prread.DiffTruncatedMarker) {
		t.Fatalf("test fixture summary looks truncated: %q", summary)
	}
	if len(summary) > prread.MaxDiffSummaryBytes {
		t.Fatalf("test fixture summary length = %d, want <= %d", len(summary), prread.MaxDiffSummaryBytes)
	}
	f.pr.diff = summary

	result, err := f.acts.AssembleEvidence(context.Background(), EvidenceRequest{
		RejectionID: f.record.ID, Record: f.record,
	})
	if err != nil {
		t.Fatalf("AssembleEvidence() error: %v", err)
	}
	if result.Status != rejection.StatusRecorded {
		t.Fatalf("status = %q, want recorded", result.Status)
	}
	if result.Bundle.Change.Truncated {
		t.Fatalf("small diff with marker literal in a patch reported Truncated=true: %q", result.Bundle.Change.Summary)
	}
	if !strings.Contains(result.Bundle.Change.Summary, prread.DiffTruncatedMarker) {
		t.Fatalf("summary lost the patch's marker literal: %q", result.Bundle.Change.Summary)
	}
}
