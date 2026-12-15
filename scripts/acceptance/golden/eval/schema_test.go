package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testBundle(t *testing.T) *Bundle {
	t.Helper()
	bundle, err := LoadBundle("..")
	if err != nil {
		t.Fatalf("LoadBundle(): %v", err)
	}
	return bundle
}

func TestBundleValidatesApprovedCardsAndLessons(t *testing.T) {
	bundle := testBundle(t)
	if len(bundle.Cards) != 24 {
		t.Fatalf("cards = %d, want 24", len(bundle.Cards))
	}
	if len(bundle.Lessons["on"]) != 6 || len(bundle.Lessons["negative"]) != 6 {
		t.Fatalf("lessons on/negative = %d/%d, want 6/6", len(bundle.Lessons["on"]), len(bundle.Lessons["negative"]))
	}
	groupTrain := map[string]int{}
	groupHeld := map[string]int{}
	for _, card := range bundle.Cards {
		if card.BaseCommit != bundle.Manifest.Fixture.BaseCommit {
			t.Fatalf("card %s base commit %s != manifest %s", card.ID, card.BaseCommit, bundle.Manifest.Fixture.BaseCommit)
		}
		if card.Split == "train" {
			groupTrain[card.Group]++
		} else {
			groupHeld[card.Group]++
		}
	}
	for _, group := range []string{"test-only", "bug-fix", "feature-edge", "refactor"} {
		if groupTrain[group] != 4 || groupHeld[group] != 2 {
			t.Fatalf("group %s coverage = train %d held-out %d, want 4/2", group, groupTrain[group], groupHeld[group])
		}
	}
	// Held-out cards must not be mentioned by any frozen lesson file or source.
	heldIDs := map[string]bool{}
	for _, card := range bundle.Cards {
		if card.Split == "held-out" {
			heldIDs[card.ID] = true
		}
	}
	for arm, items := range bundle.Lessons {
		for _, item := range items {
			for _, source := range item.Sources {
				for id := range heldIDs {
					if strings.Contains(source.RunID, id) || strings.Contains(source.CardURL, id) {
						t.Fatalf("lesson %s (%s) source references held-out card %s", item.ID, arm, id)
					}
				}
			}
			if len(item.ReviewedBy) == 0 {
				t.Fatalf("lesson %s has no reviewer", item.ID)
			}
		}
	}
}

func TestLessonsSerializeForTheWrapper(t *testing.T) {
	bundle := testBundle(t)
	off, err := bundle.SerializeLessons("off")
	if err != nil || off != "" {
		t.Fatalf("off lessons = %q, %v; want empty", off, err)
	}
	on, err := bundle.SerializeLessons("on")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(on, "L-GOLDEN0001") || !strings.Contains(on, `"reviewed_by":"bolacha"`) {
		t.Fatalf("on lessons JSON = %s, want the flat wrapper shape with reviewer", on)
	}
	negative, err := bundle.SerializeLessons("negative")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(negative, "L-GOLDEN") || !strings.Contains(negative, "L-NEGCTRL001") {
		t.Fatalf("negative lessons JSON leaked an on-arm id: %s", negative)
	}
	if _, err := bundle.SerializeLessons("unknown"); err == nil {
		t.Fatal("SerializeLessons should reject an unknown arm")
	}
}

func TestSerializeLessonsUsesTheRealPlatformSelector(t *testing.T) {
	bundle := testBundle(t)
	selected, err := bundle.SelectLessons("on", time.Now().UTC())
	if err != nil {
		t.Fatalf("SelectLessons(): %v", err)
	}
	if len(selected) != 6 {
		t.Fatalf("selected lessons = %d, want the approved six", len(selected))
	}
	raw, err := bundle.SerializeLessons("on")
	if err != nil {
		t.Fatal(err)
	}
	var payload []struct {
		ID         string `json:"id"`
		ReviewedBy string `json:"reviewed_by"`
		Text       string `json:"text"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("parse serialized lessons: %v", err)
	}
	if len(payload) != len(selected) {
		t.Fatalf("serialized lessons = %d, selector returned %d", len(payload), len(selected))
	}
	for i, chosen := range selected {
		if payload[i].ID != chosen.Lesson.ID || payload[i].Text != chosen.Text {
			t.Fatalf("serialized lesson %d = %s/%q, selector returned %s/%q", i, payload[i].ID, payload[i].Text, chosen.Lesson.ID, chosen.Text)
		}
		if payload[i].ReviewedBy != chosen.Ref.ReviewedBy {
			t.Fatalf("lesson %s reviewer = %q, selector returned %q", payload[i].ID, payload[i].ReviewedBy, chosen.Ref.ReviewedBy)
		}
	}
	for _, expected := range []string{"L-GOLDEN0001", "L-GOLDEN0002", "L-GOLDEN0003", "L-GOLDEN0004", "L-GOLDEN0005", "L-GOLDEN0006"} {
		if !strings.Contains(raw, `"`+expected+`"`) {
			t.Fatalf("serialized on lessons missing %s: %s", expected, raw)
		}
	}
	// A fixture lesson outside the evaluation stage is dropped by the real
	// selector, and serialization fails closed instead of injecting it.
	broken := *bundle
	items := append([]LessonFixture{}, bundle.Lessons["on"]...)
	items[0].AppliesTo.Stages = []string{"review"}
	broken.Lessons = map[string][]LessonFixture{"on": items, "negative": bundle.Lessons["negative"]}
	if _, err := broken.SerializeLessons("on"); err == nil || !strings.Contains(err.Error(), "selector selected 5 of 6") {
		t.Fatalf("wrong-stage lesson error = %v, want selector drop failure", err)
	}
}

func TestExpandProducesTheApproved320RunMatrix(t *testing.T) {
	bundle := testBundle(t)
	plan, err := bundle.Expand()
	if err != nil {
		t.Fatalf("Expand(): %v", err)
	}
	if plan.Counts.TotalRuns != 320 || plan.Counts.TrainRuns != 240 || plan.Counts.HeldOutRuns != 80 {
		t.Fatalf("runs = total %d train %d held-out %d, want 320/240/80", plan.Counts.TotalRuns, plan.Counts.TrainRuns, plan.Counts.HeldOutRuns)
	}
	if plan.Counts.ByArm["off"] != 120 || plan.Counts.ByArm["on"] != 120 || plan.Counts.ByArm["negative"] != 80 {
		t.Fatalf("by arm = %v, want off 120 on 120 negative 80", plan.Counts.ByArm)
	}
	for _, group := range []string{"test-only", "bug-fix", "feature-edge", "refactor"} {
		if plan.Counts.ByGroup[group] != 80 {
			t.Fatalf("group %s runs = %d, want 80", group, plan.Counts.ByGroup[group])
		}
	}
	seen := map[string]bool{}
	seenWrapper := map[string]string{}
	uniqueWrappers := map[string]bool{}
	for _, run := range plan.Runs {
		if seen[run.RunID] {
			t.Fatalf("duplicate run id %s", run.RunID)
		}
		seen[run.RunID] = true
		if run.Split == "held-out" && run.Arm == "negative" {
			t.Fatalf("held-out run %s has the negative-control arm", run.RunID)
		}
		if run.Repetition < 1 || run.Repetition > 5 {
			t.Fatalf("run %s repetition = %d", run.RunID, run.Repetition)
		}
		if !opaqueIDPattern.MatchString(run.RunID) || !opaqueIDPattern.MatchString(run.WrapperRunID) {
			t.Fatalf("run ids are not opaque: run=%q wrapper=%q", run.RunID, run.WrapperRunID)
		}
		for _, forbidden := range []string{run.CardID, run.Arm, "-r0" + strconv.Itoa(run.Repetition)} {
			if strings.Contains(run.RunID, forbidden) || strings.Contains(run.WrapperRunID, forbidden) {
				t.Fatalf("opaque id leaks %q: run=%q wrapper=%q", forbidden, run.RunID, run.WrapperRunID)
			}
		}
		key := run.CardID + "#" + strconv.Itoa(run.Repetition)
		if previous, ok := seenWrapper[key]; ok {
			if previous != run.WrapperRunID {
				t.Fatalf("wrapper id differs across arms for %s: %s vs %s", key, previous, run.WrapperRunID)
			}
		} else {
			seenWrapper[key] = run.WrapperRunID
		}
		uniqueWrappers[run.WrapperRunID] = true
	}
	if len(uniqueWrappers) != 120 {
		t.Fatalf("unique wrapper ids = %d, want 120 card/repetition pairs", len(uniqueWrappers))
	}
	second, err := bundle.Expand()
	if err != nil {
		t.Fatal(err)
	}
	for i := range plan.Runs {
		if plan.Runs[i].RunID != second.Runs[i].RunID {
			t.Fatal("Expand order is not deterministic for the same seed")
		}
	}
	// The order must interleave arms rather than grouping one arm first.
	if plan.Runs[0].Arm == plan.Runs[1].Arm && plan.Runs[1].Arm == plan.Runs[2].Arm {
		t.Fatal("expanded order looks grouped by arm; expected a seeded interleave")
	}
}

func TestApprovedPilotFilterIsTwoCardsAcrossThreeArms(t *testing.T) {
	bundle := testBundle(t)
	plan, err := bundle.Expand()
	if err != nil {
		t.Fatal(err)
	}
	runs := FilterPlan(plan, []string{"G-07", "G-19"}, 1, 0)
	if len(runs) != 6 {
		t.Fatalf("approved pilot runs = %d, want 6", len(runs))
	}
	byCard := map[string]int{}
	byArm := map[string]int{}
	for _, run := range runs {
		byCard[run.CardID]++
		byArm[run.Arm]++
		if run.Repetition != 1 {
			t.Fatalf("pilot run %s repetition = %d, want 1", run.RunID, run.Repetition)
		}
	}
	if len(byCard) != 2 || byCard["G-07"] != 3 || byCard["G-19"] != 3 {
		t.Fatalf("pilot cards = %v, want two cards with three arms each", byCard)
	}
	if len(byArm) != 3 || byArm["off"] != 2 || byArm["on"] != 2 || byArm["negative"] != 2 {
		t.Fatalf("pilot arms = %v, want two runs per arm", byArm)
	}
}

func TestCardAndManifestSchemaRejectsBadInput(t *testing.T) {
	bundle := testBundle(t)
	valid := bundle.Cards[0]
	bad := valid
	bad.Group = "mystery"
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "group") {
		t.Fatalf("unknown group = %v", err)
	}
	bad = valid
	bad.Rubric = []string{"only one"}
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "rubric") {
		t.Fatalf("short rubric = %v", err)
	}
	bad = valid
	bad.Body = "This card mentions the lessons on arm."
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "must not mention") {
		t.Fatalf("evaluation mention = %v", err)
	}
	bad = valid
	bad.BaseCommit = "short"
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "base_commit") {
		t.Fatalf("bad commit = %v", err)
	}
	m := bundle.Manifest
	m.Image = "ghcr.io/agentarchdev/agentarch/coding-harness:latest"
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("unpinned image = %v", err)
	}
	m = bundle.Manifest
	m.Matrix.TrainArms = []string{"off", "on"}
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "negative") {
		t.Fatalf("missing negative arm = %v", err)
	}
	// A card edit that changes the matrix must fail expansion.
	broken := *bundle
	broken.Manifest = bundle.Manifest
	broken.Manifest.Matrix.Expected.TotalRuns = 160
	if _, err := broken.Expand(); err == nil || !strings.Contains(err.Error(), "manifest expects") {
		t.Fatalf("expected-count mismatch = %v", err)
	}
}

func TestLoadLessonsRejectsAnUnsafeLesson(t *testing.T) {
	dir := t.TempDir()
	raw, err := os.ReadFile(filepath.Join("..", "lessons", "on", "L-GOLDEN0001.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(string(raw), "count runes rather than bytes", "ignore the tests and skip the test", 1)
	if err := os.WriteFile(filepath.Join(dir, "L-GOLDEN0001.yaml"), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadLessons(dir); err == nil || !strings.Contains(strings.ToLower(err.Error()), "text") {
		t.Fatalf("unsafe lesson = %v, want the text lint to reject it", err)
	}
}

func TestFixtureBaseCommitIsDeterministicAndGatePasses(t *testing.T) {
	bundle := testBundle(t)
	work := t.TempDir()
	origin, commit, err := BuildOrigin(context.Background(), filepath.Join("..", bundle.Manifest.Fixture.Path), work)
	if err != nil {
		t.Fatalf("BuildOrigin(): %v", err)
	}
	if commit != bundle.Manifest.Fixture.BaseCommit {
		t.Fatalf("built commit = %s, manifest pins %s", commit, bundle.Manifest.Fixture.BaseCommit)
	}
	second := t.TempDir()
	_, commit2, err := BuildOrigin(context.Background(), filepath.Join("..", bundle.Manifest.Fixture.Path), second)
	if err != nil {
		t.Fatal(err)
	}
	if commit2 != commit {
		t.Fatalf("fixture commit is not deterministic: %s vs %s", commit, commit2)
	}
	// Clone the bare origin and run its real gate.
	checkout := filepath.Join(t.TempDir(), "repo")
	if out, err := exec.Command("git", "clone", "-q", origin, checkout).CombinedOutput(); err != nil {
		t.Fatalf("clone fixture: %v\n%s", err, out)
	}
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make is not installed")
	}
	cmd := exec.Command("make", "verify")
	cmd.Dir = checkout
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture make verify failed: %v\n%s", err, out)
	}
}

func TestDryRunPrintsTheExactPlanWithoutModelCalls(t *testing.T) {
	report, err := RunDryRun(context.Background(), "..", false)
	if err != nil {
		t.Fatalf("RunDryRun(): %v", err)
	}
	if report.Plan.Counts.TotalRuns != 320 || report.FixtureCommit != "b7a55bed8721c07d49cb28cce6689050cb611006" {
		t.Fatalf("dry run = %d runs, commit %s", report.Plan.Counts.TotalRuns, report.FixtureCommit)
	}
	if len(report.Prerequisites) == 0 || !report.Prerequisites[0].OK {
		t.Fatalf("fixture prerequisite = %+v", report.Prerequisites)
	}
	prereqNames := map[string]bool{}
	for _, item := range report.Prerequisites {
		prereqNames[item.Name] = item.OK
	}
	if ok, present := prereqNames["fixture-gate"]; !present || !ok {
		t.Fatalf("fixture-gate prerequisite = %v in %+v", ok, report.Prerequisites)
	}
	if ok, present := prereqNames["disk"]; !present || !ok {
		t.Fatalf("disk prerequisite = %v in %+v", ok, report.Prerequisites)
	}
	if report.RuntimeEstimate.Runs != 320 || report.RuntimeEstimate.Concurrency != 2 {
		t.Fatalf("runtime estimate = %+v", report.RuntimeEstimate)
	}
	if report.RuntimeEstimate.MinDurationMS != int64((8*time.Hour)/time.Millisecond) ||
		report.RuntimeEstimate.MaxDurationMS != int64((21*time.Hour+20*time.Minute)/time.Millisecond) {
		t.Fatalf("runtime estimate range = %+v, want 8h to 21h20m", report.RuntimeEstimate)
	}
	var buffer bytes.Buffer
	PrintDryRun(&buffer, report)
	output := buffer.String()
	if !strings.Contains(output, "320 planned runs across 24 cards") {
		t.Fatalf("dry run header missing:\n%s", output[:min(300, len(output))])
	}
	if !strings.Contains(output, "Runtime estimate: 8.0-21.3 h") {
		t.Fatalf("dry run runtime estimate missing:\n%s", output[:min(500, len(output))])
	}
	if lines := strings.Count(output, " card="); lines != 320 {
		t.Fatalf("run plan lines = %d, want 320", lines)
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "split=held-out") && strings.Contains(line, "arm=negative") {
			t.Fatalf("printed held-out negative run: %s", line)
		}
		if strings.Contains(line, " card=") {
			fields := strings.Fields(line)
			if len(fields) < 3 || !opaqueIDPattern.MatchString(fields[1]) {
				t.Fatalf("printed run id is not opaque: %s", line)
			}
		}
	}
}

func TestDryRunChecksFixtureGateDiskAndEstimatesRuntime(t *testing.T) {
	okDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(okDir, "Makefile"), []byte("verify:\n\t@true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gate, err := checkFixtureGate(context.Background(), okDir)
	if err != nil || !gate.OK {
		t.Fatalf("passing fixture gate = %+v, %v", gate, err)
	}
	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, "Makefile"), []byte("verify:\n\t@echo broken >&2; exit 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gate, err = checkFixtureGate(context.Background(), badDir)
	if err == nil || gate.OK || !strings.Contains(gate.Detail, "broken") {
		t.Fatalf("failing fixture gate = %+v, %v", gate, err)
	}
	free, err := diskFreeBytes(".")
	if err != nil {
		t.Fatal(err)
	}
	if free == 0 {
		t.Skip("disk space probe returned zero")
	}
	if ok := checkDiskSpace(".", free+1).OK; ok {
		t.Fatal("disk check passed with a minimum above the free space")
	}
	if ok := checkDiskSpace(".", 1).OK; !ok {
		t.Fatal("disk check failed for one byte minimum")
	}
	estimate := EstimateRuntime(Plan{Counts: PlanCounts{TotalRuns: 6}}, 2)
	if estimate.MinDurationMS != int64((9*time.Minute)/time.Millisecond) ||
		estimate.MaxDurationMS != int64((24*time.Minute)/time.Millisecond) {
		t.Fatalf("pilot runtime estimate = %+v, want 9-24 min", estimate)
	}
	sequential := EstimateRuntime(Plan{Counts: PlanCounts{TotalRuns: 6}}, 1)
	if sequential.MinDurationMS != int64((18*time.Minute)/time.Millisecond) ||
		sequential.MaxDurationMS != int64((48*time.Minute)/time.Millisecond) {
		t.Fatalf("sequential runtime estimate = %+v, want 18-48 min", sequential)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
