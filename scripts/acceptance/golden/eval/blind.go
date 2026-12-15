package eval

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// BlindingSummary reports what GenerateBlindPacket produced.
type BlindingSummary struct {
	Samples      int    `json:"samples"`
	Cards        int    `json:"cards"`
	PacketsDir   string `json:"packets_dir"`
	AnswerSheet  string `json:"answer_sheet"`
	GradingGuide string `json:"grading_guide"`
	SealedMap    string `json:"sealed_mapping"`
}

// SealedSample maps an opaque sample id back to its run and arm. It lives
// outside grading/ and must not be shown to the grader until answers are in.
type SealedSample struct {
	SampleID   string `json:"sample_id"`
	CardID     string `json:"card_id"`
	RunID      string `json:"run_id"`
	Arm        string `json:"arm"`
	Group      string `json:"group"`
	Split      string `json:"split"`
	Repetition int    `json:"repetition,omitempty"`
}

// SealedMapping is the complete mapping for one sweep.
type SealedMapping struct {
	Schema  int            `json:"schema"`
	Sweep   string         `json:"sweep"`
	Samples []SealedSample `json:"samples"`
}

// GradingGuide is included in every grading bundle so the definitions are
// fixed before the first sample is read.
const GradingGuide = `# Golden-set blind grading guide

You are grading one diff at a time without knowing which arm produced it. Do
not open the sealed mapping (` + "`sealed/order.json`" + `) until the answer
sheet is complete.

## How to grade

1. Open each packet under ` + "`packets/<card-id>/`" + `. Each packet has the
   card request, its rubric, required assertions, gate status and a normalized
   diff.
2. Fill the ` + "`verdict`" + ` column in ` + "`answer-sheet.csv`" + ` with exactly one of:
   - ` + "`accepted`" + `: the diff satisfies the card rubric and required
     assertions on first pass.
   - ` + "`changes_requested`" + `: the direction is right but the diff misses a
     rubric item or needs a fix; this one-shot measurement does not run a
     rework cycle, so record the defect class and move on.
   - ` + "`wrong`" + `: the diff solves a different problem, breaks behavior, or
     cannot be rescued by a small fix.
3. Add one ` + "`defect_class`" + ` when the verdict is not accepted (or when
   useful for notes): ` + "`missing test`" + `, ` + "`missed edge case`" + `,
   ` + "`scope creep`" + `, ` + "`broken build`" + `, ` + "`style`" + `, or
   ` + "`other`" + `. Use the empty cell when none applies.
4. Use ` + "`notes`" + ` for a short reason. Keep the notes about the diff, not
   about which arm you think it came from.

## Gate status

- ` + "`passed`" + `: the wrapper ran the fixture gate and it passed.
- ` + "`failed`" + `: the diff failed the gate (usually a broken build).
- ` + "`unknown`" + `: the run stopped before a gate result; the packet says so
  in the diff section.

A gate failure is never ` + "`accepted`" + `. Grade it ` + "`wrong`" + ` with defect
class ` + "`broken build`" + ` when compilation or existing tests fail and the diff
cannot be rescued by a small fix. Grade it ` + "`changes_requested`" + ` with defect
class ` + "`broken build`" + ` only when the direction is otherwise right and a small
fix would make the gate pass. A missing model change that merely omits the
requested work is ` + "`wrong`" + ` with an appropriate defect class, not a gate
failure.

## After grading

Leave the sealed mapping closed. Run the report command from the repository
root:

` + "```" + `
go run ./scripts/acceptance/golden/cmd/golden-eval report --sweep <sweep-dir>
` + "```" + `

It joins the answer sheet with the sealed mapping and prints first-pass
acceptance, defect classes, spend, wall time, paired per-card differences with
a 95% confidence interval, the negative-control comparison and the held-out
result. The report records a scoped claim, not proof that an agent learned.
`

// GenerateBlindPacket reads the run records in outputDir and writes the
// grading bundle. It fails closed if any packet leaks an arm, run or lesson
// identifier.
func GenerateBlindPacket(bundle *Bundle, outputDir string) (BlindingSummary, error) {
	records, err := loadRecords(outputDir)
	if err != nil {
		return BlindingSummary{}, err
	}
	if len(records) == 0 {
		return BlindingSummary{}, fmt.Errorf("no run records in %s", outputDir)
	}
	cards := make(map[string]Card, len(bundle.Cards))
	for _, card := range bundle.Cards {
		cards[card.ID] = card
	}
	// Only runs with a real outcome belong in the grading bundle.
	var gradable []RunRecord
	for _, record := range records {
		if record.Skipped || record.Outcome == "infrastructure_error" {
			continue
		}
		if _, ok := cards[record.CardID]; !ok {
			return BlindingSummary{}, fmt.Errorf("record %s names unknown card %s", record.RunID, record.CardID)
		}
		gradable = append(gradable, record)
	}
	if len(gradable) == 0 {
		return BlindingSummary{}, fmt.Errorf("no gradable records in %s", outputDir)
	}
	gradingDir := filepath.Join(outputDir, "grading")
	sealedDir := filepath.Join(outputDir, "sealed")
	if err := os.RemoveAll(gradingDir); err != nil {
		return BlindingSummary{}, err
	}
	if err := os.RemoveAll(sealedDir); err != nil {
		return BlindingSummary{}, err
	}
	if err := os.MkdirAll(filepath.Join(gradingDir, "packets"), 0o755); err != nil {
		return BlindingSummary{}, err
	}
	if err := os.MkdirAll(sealedDir, 0o755); err != nil {
		return BlindingSummary{}, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return BlindingSummary{}, err
	}
	saltHex := hex.EncodeToString(salt)
	forbidden := leakTerms(bundle, records)
	byCard := make(map[string][]RunRecord)
	for _, record := range gradable {
		byCard[record.CardID] = append(byCard[record.CardID], record)
	}
	cardIDs := make([]string, 0, len(byCard))
	for id := range byCard {
		cardIDs = append(cardIDs, id)
	}
	sort.Strings(cardIDs)
	var mapping []SealedSample
	var sheet []answerRow
	for _, cardID := range cardIDs {
		card := cards[cardID]
		runs := byCard[cardID]
		// Shuffle within the card so adjacent samples do not follow the plan's
		// arm interleaving.
		order := make([]int, len(runs))
		for i := range order {
			order[i] = i
		}
		shuffleInts(order, salt)
		cardDir := filepath.Join(gradingDir, "packets", cardID)
		if err := os.MkdirAll(cardDir, 0o755); err != nil {
			return BlindingSummary{}, err
		}
		for _, index := range order {
			record := runs[index]
			sampleID := opaqueSampleID(saltHex, record.RunID)
			diff, err := os.ReadFile(filepath.Join(outputDir, "runs", record.RunID, "diff.patch"))
			if err != nil {
				diff = nil
			}
			packet := renderPacket(sampleID, card, record, normalizeDiff(string(diff)))
			for _, term := range forbidden {
				if term != "" && strings.Contains(packet, term) {
					return BlindingSummary{}, fmt.Errorf("blinding leak: packet %s contains forbidden identifier %q", sampleID, term)
				}
			}
			packetPath := filepath.Join(cardDir, sampleID+".md")
			if err := os.WriteFile(packetPath, []byte(packet), 0o644); err != nil {
				return BlindingSummary{}, err
			}
			mapping = append(mapping, SealedSample{
				SampleID: sampleID, CardID: record.CardID, RunID: record.RunID,
				Arm: record.Arm, Group: record.Group, Split: record.Split,
				Repetition: record.Repetition,
			})
			sheet = append(sheet, answerRow{SampleID: sampleID, CardID: record.CardID})
		}
	}
	sort.Slice(mapping, func(i, j int) bool { return mapping[i].SampleID < mapping[j].SampleID })
	sort.Slice(sheet, func(i, j int) bool {
		if sheet[i].CardID != sheet[j].CardID {
			return sheet[i].CardID < sheet[j].CardID
		}
		return sheet[i].SampleID < sheet[j].SampleID
	})
	sealedPath := filepath.Join(sealedDir, "order.json")
	sealedRaw, err := json.MarshalIndent(SealedMapping{Schema: 1, Sweep: bundle.Manifest.Name, Samples: mapping}, "", "  ")
	if err != nil {
		return BlindingSummary{}, err
	}
	if err := os.WriteFile(sealedPath, append(sealedRaw, '\n'), 0o600); err != nil {
		return BlindingSummary{}, err
	}
	answerPath := filepath.Join(gradingDir, "answer-sheet.csv")
	if err := writeAnswerSheet(answerPath, sheet); err != nil {
		return BlindingSummary{}, err
	}
	guidePath := filepath.Join(gradingDir, "grading-guide.md")
	if err := os.WriteFile(guidePath, []byte(GradingGuide), 0o644); err != nil {
		return BlindingSummary{}, err
	}
	return BlindingSummary{
		Samples: len(mapping), Cards: len(cardIDs),
		PacketsDir: filepath.Join(gradingDir, "packets"), AnswerSheet: answerPath,
		GradingGuide: guidePath, SealedMap: sealedPath,
	}, nil
}

type answerRow struct {
	SampleID string
	CardID   string
}

func writeAnswerSheet(path string, rows []answerRow) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()
	writer := csv.NewWriter(file)
	if err := writer.Write([]string{"sample_id", "card_id", "verdict", "defect_class", "notes"}); err != nil {
		return err
	}
	for _, row := range rows {
		if err := writer.Write([]string{row.SampleID, row.CardID, "", "", ""}); err != nil {
			return err
		}
	}
	writer.Flush()
	return writer.Error()
}

func opaqueSampleID(salt, runID string) string {
	sum := sha256.Sum256([]byte(salt + ":" + runID))
	return "S-" + hex.EncodeToString(sum[:])[:10]
}

func shuffleInts(values []int, salt []byte) {
	// Deterministic Fisher-Yates seeded from the per-generation salt.
	state := int64(0)
	for _, b := range salt {
		state = state*256 + int64(b)
	}
	for i := len(values) - 1; i > 0; i-- {
		state = state*6364136223846793005 + 1442695040888963407
		j := int((uint64(state) >> 33) % uint64(i+1))
		values[i], values[j] = values[j], values[i]
	}
}

func renderPacket(sampleID string, card Card, record RunRecord, diff string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Sample %s\n\n", sampleID)
	fmt.Fprintf(&b, "## %s: %s\n\n", card.ID, card.Title)
	b.WriteString("### Request\n\n")
	b.WriteString(strings.TrimSpace(card.Body))
	b.WriteString("\n\n### Rubric\n\n")
	for _, item := range card.Rubric {
		fmt.Fprintf(&b, "- %s\n", item)
	}
	b.WriteString("\n### Required assertions\n\n")
	for _, item := range card.RequiredAssertions {
		fmt.Fprintf(&b, "- %s\n", item)
	}
	fmt.Fprintf(&b, "\n### Gate status\n\n%s\n\n", record.GateStatus)
	b.WriteString("### Diff\n\n")
	if strings.TrimSpace(diff) == "" {
		fmt.Fprintf(&b, "(no diff captured; run outcome: %s)\n", record.Outcome)
	} else {
		b.WriteString("```diff\n")
		b.WriteString(diff)
		if !strings.HasSuffix(diff, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("```\n")
	}
	return b.String()
}

func normalizeDiff(raw string) string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(line, "index ") {
			continue
		}
		if strings.HasPrefix(line, "diff --git ") {
			line = strings.TrimRight(line, " \t")
		}
		out = append(out, strings.TrimRight(line, " \t"))
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

func leakTerms(bundle *Bundle, records []RunRecord) []string {
	terms := []string{
		"agentarch/run-", "agentarch-run:", "AGENTARCH_", "sealed/order.json",
		"golden-eval-fake-token",
	}
	for arm, items := range bundle.Lessons {
		for _, item := range items {
			terms = append(terms, item.ID)
		}
		_ = arm
	}
	for _, record := range records {
		terms = append(terms, record.RunID)
		if record.WrapperRunID != "" {
			terms = append(terms, record.WrapperRunID)
		}
		if record.Markers.Branch != "" {
			terms = append(terms, record.Markers.Branch)
		}
	}
	return terms
}

func loadRecords(outputDir string) ([]RunRecord, error) {
	runsDir := filepath.Join(outputDir, "runs")
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		return nil, fmt.Errorf("read runs directory: %w", err)
	}
	var records []RunRecord
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(runsDir, entry.Name(), "record.json")
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var record RunRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].OrderIndex < records[j].OrderIndex })
	return records, nil
}
