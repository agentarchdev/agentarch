package eval

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
	var buffer bytes.Buffer
	PrintDryRun(&buffer, report)
	output := buffer.String()
	if !strings.Contains(output, "320 planned runs across 24 cards") {
		t.Fatalf("dry run header missing:\n%s", output[:min(300, len(output))])
	}
	if lines := strings.Count(output, " card="); lines != 320 {
		t.Fatalf("run plan lines = %d, want 320", lines)
	}
	if strings.Contains(output, "golden-G-05-negative") && strings.Contains(output, "held-out") {
		// A held-out run with the negative arm would be a matrix error already;
		// this is a compact assertion that the printed arm/split pair is sane.
		for _, line := range strings.Split(output, "\n") {
			if strings.Contains(line, "split=held-out") && strings.Contains(line, "arm=negative") {
				t.Fatalf("printed held-out negative run: %s", line)
			}
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
