package eval

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type syntheticRun struct {
	RunID      string
	CardID     string
	Group      string
	Split      string
	Arm        string
	Repetition int
	Outcome    string
	Gate       string
	Diff       string
	Spend      float64
	Duration   int64
	Lessons    []string
}

func writeSyntheticSweep(t *testing.T, runs []syntheticRun) string {
	t.Helper()
	dir := t.TempDir()
	for index, item := range runs {
		runID := item.RunID
		if runID == "" {
			runID = fmt.Sprintf("golden-%s-%s-r%02d", item.CardID, item.Arm, item.Repetition)
		}
		runDir := filepath.Join(dir, "runs", runID)
		if err := os.MkdirAll(runDir, 0o755); err != nil {
			t.Fatal(err)
		}
		record := RunRecord{
			Schema: 1, RunID: runID, CardID: item.CardID, Group: item.Group,
			Split: item.Split, Arm: item.Arm, Repetition: item.Repetition,
			OrderIndex: index, Outcome: item.Outcome, GateStatus: item.Gate,
			LessonsInjected: item.Lessons, SpendUSD: item.Spend,
			DurationMS: item.Duration, DiffBytes: len(item.Diff),
			Markers: Markers{Branch: "agentarch/run-" + runID},
		}
		if record.Outcome == "" {
			record.Outcome = "succeeded"
		}
		if record.GateStatus == "" {
			record.GateStatus = "passed"
		}
		raw, err := json.MarshalIndent(record, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runDir, "record.json"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
		diff := item.Diff
		if diff == "" {
			diff = "diff --git a/README.md b/README.md\nindex 1234567..89abcde 100644\n--- a/README.md\n+++ b/README.md\n@@ -1 +1 @@\n-old\n+new for " + item.CardID + "\n"
		}
		if err := os.WriteFile(filepath.Join(runDir, "diff.patch"), []byte(diff), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func sampleSweep(t *testing.T) string {
	t.Helper()
	lessons := []string{"L-GOLDEN0001", "L-GOLDEN0002"}
	negative := []string{"L-NEGCTRL001", "L-NEGCTRL002"}
	return writeSyntheticSweep(t, []syntheticRun{
		{CardID: "G-01", Group: "test-only", Split: "train", Arm: "off", Repetition: 1, Outcome: "succeeded", Gate: "passed", Spend: 0.01, Duration: 1000},
		{CardID: "G-01", Group: "test-only", Split: "train", Arm: "on", Repetition: 1, Outcome: "succeeded", Gate: "passed", Spend: 0.02, Duration: 2000, Lessons: lessons},
		{CardID: "G-01", Group: "test-only", Split: "train", Arm: "negative", Repetition: 1, Outcome: "succeeded", Gate: "passed", Spend: 0.015, Duration: 1500, Lessons: negative},
		{CardID: "G-02", Group: "test-only", Split: "train", Arm: "off", Repetition: 1, Outcome: "failed", Gate: "failed", Spend: 0.01, Duration: 1000},
		{CardID: "G-02", Group: "test-only", Split: "train", Arm: "on", Repetition: 1, Outcome: "succeeded", Gate: "passed", Spend: 0.02, Duration: 2000, Lessons: lessons},
		{CardID: "G-02", Group: "test-only", Split: "train", Arm: "negative", Repetition: 1, Outcome: "succeeded", Gate: "passed", Spend: 0.015, Duration: 1500, Lessons: negative},
		{CardID: "G-05", Group: "test-only", Split: "held-out", Arm: "off", Repetition: 1, Outcome: "failed", Gate: "failed", Spend: 0.01, Duration: 1000},
		{CardID: "G-05", Group: "test-only", Split: "held-out", Arm: "on", Repetition: 1, Outcome: "succeeded", Gate: "passed", Spend: 0.02, Duration: 2000, Lessons: lessons},
	})
}

func TestGenerateBlindPacketIsBlindAndSealed(t *testing.T) {
	bundle := testBundle(t)
	sweep := sampleSweep(t)
	summary, err := GenerateBlindPacket(bundle, sweep)
	if err != nil {
		t.Fatalf("GenerateBlindPacket(): %v", err)
	}
	if summary.Samples != 8 || summary.Cards != 3 {
		t.Fatalf("summary = %+v, want 8 samples across 3 cards", summary)
	}
	raw, err := os.ReadFile(summary.SealedMap)
	if err != nil {
		t.Fatal(err)
	}
	var mapping SealedMapping
	if err := json.Unmarshal(raw, &mapping); err != nil {
		t.Fatal(err)
	}
	if len(mapping.Samples) != 8 {
		t.Fatalf("sealed samples = %d, want 8", len(mapping.Samples))
	}
	if strings.Contains(summary.SealedMap, filepath.Join("grading")) {
		t.Fatal("sealed mapping must live outside grading/")
	}
	seen := map[string]bool{}
	for _, sample := range mapping.Samples {
		if seen[sample.SampleID] {
			t.Fatalf("duplicate sample id %s", sample.SampleID)
		}
		seen[sample.SampleID] = true
		if !strings.HasPrefix(sample.SampleID, "S-") {
			t.Fatalf("sample id %q is not opaque (S- prefix)", sample.SampleID)
		}
		if strings.Contains(sample.SampleID, sample.Arm) && sample.Arm != "on" {
			t.Fatalf("sample id %q leaks arm %q", sample.SampleID, sample.Arm)
		}
	}
	// Packets exist, are readable, and contain no arm, run, lesson or log
	// identifiers.
	packets, err := filepath.Glob(filepath.Join(summary.PacketsDir, "*", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(packets) != 8 {
		t.Fatalf("packet files = %d, want 8", len(packets))
	}
	forbidden := []string{"L-GOLDEN", "L-NEGCTRL", "agentarch/run-", "agentarch-run:", "AGENTARCH_", "sealed/order.json", "golden-eval-fake-token"}
	for _, sample := range mapping.Samples {
		forbidden = append(forbidden, sample.RunID)
	}
	for _, path := range packets {
		content := string(readFile(t, path))
		if !strings.Contains(content, "# Sample S-") || !strings.Contains(content, "### Rubric") || !strings.Contains(content, "### Diff") {
			t.Fatalf("packet %s is missing expected sections", path)
		}
		if strings.Contains(content, "index 1234567..89abcde") {
			t.Fatalf("packet %s was not normalized (index line remains)", path)
		}
		for _, term := range forbidden {
			if strings.Contains(content, term) {
				t.Fatalf("packet %s leaks %q", path, term)
			}
		}
	}
	// The answer sheet has a blank verdict for every sample.
	sheet, err := readAnswerSheet(summary.AnswerSheet)
	if err != nil {
		t.Fatal(err)
	}
	if len(sheet) != 8 {
		t.Fatalf("answer sheet rows = %d, want 8", len(sheet))
	}
	for _, row := range sheet {
		if row.Verdict != "" || row.DefectClass != "" {
			t.Fatalf("answer sheet row is prefilled: %+v", row)
		}
		if !seen[row.SampleID] {
			t.Fatalf("answer sheet sample %s has no sealed mapping", row.SampleID)
		}
	}
	guide := string(readFile(t, summary.GradingGuide))
	for _, want := range []string{"accepted", "changes_requested", "wrong", "sealed", "A gate failure is never", "broken build"} {
		if !strings.Contains(guide, want) {
			t.Fatalf("grading guide missing %q", want)
		}
	}
	// A packet that inherits a lesson id from the diff fails closed.
	leaky := writeSyntheticSweep(t, []syntheticRun{
		{CardID: "G-01", Group: "test-only", Split: "train", Arm: "on", Repetition: 1,
			Diff: "diff --git a/x b/x\n+L-GOLDEN0001 leak\n", Lessons: []string{"L-GOLDEN0001"}},
	})
	if _, err := GenerateBlindPacket(bundle, leaky); err == nil || !strings.Contains(err.Error(), "blinding leak") {
		t.Fatalf("leaky diff error = %v, want blinding leak", err)
	}
}

func TestNormalizeDiffStripsIndexAndNormalizesNewlines(t *testing.T) {
	raw := "diff --git a/a.go b/a.go \r\nindex 111..222 100644\r\n--- a/a.go\r\n+++ b/a.go\r\n@@ -1 +1 @@\r\n-x\r\n+y   \r\n\r\n"
	got := normalizeDiff(raw)
	want := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-x\n+y\n"
	if got != want {
		t.Fatalf("normalizeDiff() =\n%q\nwant\n%q", got, want)
	}
	if normalizeDiff("\r\n\r\n") != "" {
		t.Fatal("empty diff should normalize to empty")
	}
}

func writeAnswersForSampleSweep(t *testing.T, sweep string, verdicts map[string][2]string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(sweep, "sealed", "order.json"))
	if err != nil {
		t.Fatal(err)
	}
	var mapping SealedMapping
	if err := json.Unmarshal(raw, &mapping); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filepath.Join(sweep, "grading", "answer-sheet.csv"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	writer := csv.NewWriter(file)
	_ = writer.Write([]string{"sample_id", "card_id", "verdict", "defect_class", "notes"})
	for _, sample := range mapping.Samples {
		verdict := verdicts[sample.RunID]
		if err := writer.Write([]string{sample.SampleID, sample.CardID, verdict[0], verdict[1], "note"}); err != nil {
			t.Fatal(err)
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		t.Fatal(err)
	}
}

func TestComputeReportCalculatesPairedAndSplitResults(t *testing.T) {
	bundle := testBundle(t)
	sweep := sampleSweep(t)
	if _, err := GenerateBlindPacket(bundle, sweep); err != nil {
		t.Fatal(err)
	}
	writeAnswersForSampleSweep(t, sweep, map[string][2]string{
		"golden-G-01-off-r01":      {"accepted", ""},
		"golden-G-01-on-r01":       {"accepted", ""},
		"golden-G-01-negative-r01": {"wrong", "broken build"},
		"golden-G-02-off-r01":      {"changes_requested", "missing test"},
		"golden-G-02-on-r01":       {"accepted", ""},
		"golden-G-02-negative-r01": {"changes_requested", "style"},
		"golden-G-05-off-r01":      {"changes_requested", "missed edge case"},
		"golden-G-05-on-r01":       {"accepted", ""},
	})
	report, err := ComputeReport(bundle, sweep)
	if err != nil {
		t.Fatalf("ComputeReport(): %v", err)
	}
	if report.Samples != 8 || report.Graded != 8 {
		t.Fatalf("samples/graded = %d/%d, want 8/8", report.Samples, report.Graded)
	}
	if report.Arms["off"].Graded != 3 || report.Arms["off"].AcceptanceRate != 1.0/3.0 {
		t.Fatalf("off arm = %+v", report.Arms["off"])
	}
	if report.Arms["on"].Accepted != 3 || report.Arms["on"].AcceptanceRate != 1 {
		t.Fatalf("on arm = %+v", report.Arms["on"])
	}
	if report.Arms["negative"].Graded != 2 || report.Arms["negative"].AcceptanceRate != 0 {
		t.Fatalf("negative arm = %+v", report.Arms["negative"])
	}
	if math.Abs(report.Arms["on"].MeanSpendUSD-0.02) > 1e-9 || report.Arms["on"].MeanDurationMS != 2000 {
		t.Fatalf("on spend/duration = %+v", report.Arms["on"])
	}
	train := report.Train
	if train.OffAcceptance != 0.5 || train.OnAcceptance != 1 || train.NegativeAcceptance == nil || *train.NegativeAcceptance != 0 {
		t.Fatalf("train rates = %+v", train)
	}
	if train.OnMinusOff.Mean != 0.5 || train.OnMinusOff.Cards != 2 || train.OnMinusOff.CI95[0] != 0 || train.OnMinusOff.CI95[1] != 1 {
		t.Fatalf("train on-off = %+v", train.OnMinusOff)
	}
	if train.NegativeMinusOff == nil || train.NegativeMinusOff.Mean != -0.5 {
		t.Fatalf("train negative-off = %+v", train.NegativeMinusOff)
	}
	if train.OnMinusNegative == nil || train.OnMinusNegative.Mean != 1 {
		t.Fatalf("train on-negative = %+v", train.OnMinusNegative)
	}
	if report.Splits["train"]["off"].DefectClasses["missing test"] != 1 {
		t.Fatalf("train off defects = %v", report.Splits["train"]["off"].DefectClasses)
	}
	if report.Splits["train"]["negative"].DefectClasses["broken build"] != 1 || report.Splits["train"]["negative"].DefectClasses["style"] != 1 {
		t.Fatalf("train negative defects = %v", report.Splits["train"]["negative"].DefectClasses)
	}
	if report.Splits["held-out"]["off"].DefectClasses["missed edge case"] != 1 {
		t.Fatalf("held-out off defects = %v", report.Splits["held-out"]["off"].DefectClasses)
	}
	if report.HeldOut == nil {
		t.Fatal("held-out comparison missing")
	}
	if report.HeldOut.OffAcceptance != 0 || report.HeldOut.OnAcceptance != 1 || report.HeldOut.OnMinusOff.Mean != 1 || report.HeldOut.OnMinusOff.Cards != 1 {
		t.Fatalf("held-out comparison = %+v", report.HeldOut)
	}
	if report.HeldOut.NegativeAcceptance != nil {
		t.Fatal("held-out should not have a negative arm")
	}
	if math.Abs(report.SpendUSD-0.12) > 1e-9 || report.TotalDurationMS != 12000 {
		t.Fatalf("totals = spend %v duration %d", report.SpendUSD, report.TotalDurationMS)
	}
	if report.LessonUsage["L-GOLDEN0001"] != 3 || report.LessonUsage["L-GOLDEN0002"] != 3 {
		t.Fatalf("lesson usage = %v", report.LessonUsage)
	}
	if len(report.PerCard) != 3 {
		t.Fatalf("per-card entries = %d, want 3", len(report.PerCard))
	}
	var g02 CardPaired
	for _, card := range report.PerCard {
		if card.CardID == "G-02" {
			g02 = card
		}
	}
	if g02.Rates["off"] != 0 || g02.Rates["on"] != 1 || g02.Rates["negative"] != 0 {
		t.Fatalf("G-02 rates = %+v", g02)
	}
	markdown := FormatReportMarkdown(report)
	for _, want := range []string{
		"Training on - off: +0.500", "Held-out on - off: +1.000",
		"L-GOLDEN0001: 3 runs", "Limits of this result", "missing test: 1",
		"| G-05 | test-only | held-out | 1/1/- | 0.000/1.000/- |",
	} {
		if !strings.Contains(markdown, want) {
			t.Fatalf("markdown report missing %q:\n%s", want, markdown)
		}
	}
}

func TestComputeReportRejectsIncompleteAndInvalidAnswers(t *testing.T) {
	bundle := testBundle(t)
	sweep := sampleSweep(t)
	if _, err := GenerateBlindPacket(bundle, sweep); err != nil {
		t.Fatal(err)
	}
	// Blank verdicts are ungraded, not silently treated as wrong.
	if _, err := ComputeReport(bundle, sweep); err == nil || !strings.Contains(err.Error(), "ungraded") {
		t.Fatalf("blank answers error = %v, want ungraded", err)
	}
	writeAnswersForSampleSweep(t, sweep, map[string][2]string{
		"golden-G-01-off-r01": {"maybe", ""},
	})
	if _, err := ComputeReport(bundle, sweep); err == nil || !strings.Contains(err.Error(), "verdict") {
		t.Fatalf("invalid verdict error = %v, want verdict", err)
	}
	writeAnswersForSampleSweep(t, sweep, map[string][2]string{
		"golden-G-01-off-r01": {"changes_requested", "invented class"},
	})
	if _, err := ComputeReport(bundle, sweep); err == nil || !strings.Contains(err.Error(), "defect_class") {
		t.Fatalf("invalid defect error = %v, want defect_class", err)
	}
}

func TestPairedDiffCI(t *testing.T) {
	empty := PairedDiffCI(nil, 100, 1)
	if empty.Mean != 0 || empty.Cards != 0 {
		t.Fatalf("empty CI = %+v", empty)
	}
	same := PairedDiffCI([]float64{1, 1, 1}, 500, 1)
	if same.Mean != 1 || same.CI95[0] != 1 || same.CI95[1] != 1 || same.Cards != 3 {
		t.Fatalf("same CI = %+v", same)
	}
	diffs := []float64{0, 0.5, 1, 1}
	first := PairedDiffCI(diffs, 5000, 7)
	second := PairedDiffCI(diffs, 5000, 7)
	if first != second {
		t.Fatalf("bootstrap is not deterministic: %+v vs %+v", first, second)
	}
	if first.Mean != 0.625 || first.Cards != 4 || first.CI95[0] > first.CI95[1] {
		t.Fatalf("CI = %+v", first)
	}
	if first.CI95[0] < 0 || first.CI95[1] > 1 {
		t.Fatalf("CI outside the possible rate range: %+v", first)
	}
}
