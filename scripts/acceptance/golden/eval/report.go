package eval

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

var allowedVerdicts = map[string]bool{
	"accepted": true, "changes_requested": true, "wrong": true,
}

var allowedDefects = map[string]bool{
	"": true, "missing test": true, "missed edge case": true, "scope creep": true,
	"broken build": true, "style": true, "other": true,
}

// Answer is one filled row of the answer sheet.
type Answer struct {
	SampleID    string
	CardID      string
	Verdict     string
	DefectClass string
	Notes       string
}

// ArmStats summarizes one arm.
type ArmStats struct {
	Graded           int            `json:"graded"`
	Accepted         int            `json:"accepted"`
	ChangesRequested int            `json:"changes_requested"`
	Wrong            int            `json:"wrong"`
	AcceptanceRate   float64        `json:"acceptance_rate"`
	AcceptanceCI95   [2]float64     `json:"acceptance_ci95"`
	DefectClasses    map[string]int `json:"defect_classes,omitempty"`
	SpendUSD         float64        `json:"spend_usd"`
	MeanSpendUSD     float64        `json:"mean_spend_usd"`
	TotalDurationMS  int64          `json:"total_duration_ms"`
	MeanDurationMS   int64          `json:"mean_duration_ms"`
}

// DiffCI is a paired difference with a bootstrap 95% confidence interval.
type DiffCI struct {
	Mean  float64    `json:"mean"`
	CI95  [2]float64 `json:"ci95"`
	Cards int        `json:"cards"`
}

// Comparison holds the arm rates and paired differences for one split.
type Comparison struct {
	OffAcceptance      float64  `json:"off_acceptance"`
	OnAcceptance       float64  `json:"on_acceptance"`
	NegativeAcceptance *float64 `json:"negative_acceptance,omitempty"`
	OnMinusOff         DiffCI   `json:"on_minus_off"`
	NegativeMinusOff   *DiffCI  `json:"negative_minus_off,omitempty"`
	OnMinusNegative    *DiffCI  `json:"on_minus_negative,omitempty"`
}

// CardPaired is one card's per-arm rates for audit.
type CardPaired struct {
	CardID string             `json:"card_id"`
	Group  string             `json:"group"`
	Split  string             `json:"split"`
	Graded map[string]int     `json:"graded"`
	Rates  map[string]float64 `json:"rates"`
}

// Report is the complete golden-set result.
type Report struct {
	Schema          int                            `json:"schema"`
	Sweep           string                         `json:"sweep"`
	Samples         int                            `json:"samples"`
	Graded          int                            `json:"graded"`
	Arms            map[string]ArmStats            `json:"arms"`
	Splits          map[string]map[string]ArmStats `json:"splits"`
	Train           Comparison                     `json:"train"`
	HeldOut         *Comparison                    `json:"held_out,omitempty"`
	PerCard         []CardPaired                   `json:"per_card"`
	SpendUSD        float64                        `json:"spend_usd"`
	TotalDurationMS int64                          `json:"total_duration_ms"`
	LessonUsage     map[string]int                 `json:"lesson_usage"`
	Limits          string                         `json:"limits"`
}

const ReportLimits = "This result is scoped to these cards, this model, this fixture commit and this frozen lesson set. " +
	"It cannot show that one lesson caused one change, that the grader's judgement was right, that the model learned rather than read a longer prompt, " +
	"that the effect generalizes to unseen cards, other repositories, other models or another quarter, or that the loop is safe. " +
	"A wrong lesson can still harm a card it does not fit."

// ComputeReport joins the grading answer sheet with the sealed mapping and run
// records, and computes the paired report.
func ComputeReport(bundle *Bundle, outputDir string) (Report, error) {
	records, err := loadRecords(outputDir)
	if err != nil {
		return Report{}, err
	}
	sealedPath := filepath.Join(outputDir, "sealed", "order.json")
	raw, err := os.ReadFile(sealedPath)
	if err != nil {
		return Report{}, fmt.Errorf("read sealed mapping: %w", err)
	}
	var mapping SealedMapping
	if err := json.Unmarshal(raw, &mapping); err != nil {
		return Report{}, fmt.Errorf("parse sealed mapping: %w", err)
	}
	if len(mapping.Samples) == 0 {
		return Report{}, errors.New("sealed mapping has no samples")
	}
	byRun := make(map[string]RunRecord, len(records))
	for _, record := range records {
		byRun[record.RunID] = record
	}
	answers, err := readAnswerSheet(filepath.Join(outputDir, "grading", "answer-sheet.csv"))
	if err != nil {
		return Report{}, err
	}
	answerBySample := make(map[string]Answer, len(answers))
	for _, answer := range answers {
		if _, ok := answerBySample[answer.SampleID]; ok {
			return Report{}, fmt.Errorf("answer sheet repeats sample %s", answer.SampleID)
		}
		answerBySample[answer.SampleID] = answer
	}
	known := make(map[string]bool, len(mapping.Samples))
	for _, sample := range mapping.Samples {
		known[sample.SampleID] = true
		answer, ok := answerBySample[sample.SampleID]
		if !ok || strings.TrimSpace(answer.Verdict) == "" {
			continue
		}
		if answer.CardID != sample.CardID {
			return Report{}, fmt.Errorf("sample %s: answer card_id %q does not match mapping %q", sample.SampleID, answer.CardID, sample.CardID)
		}
	}
	// Reject answers for unknown samples.
	for _, answer := range answers {
		if !known[answer.SampleID] {
			return Report{}, fmt.Errorf("answer sheet has unknown sample %s", answer.SampleID)
		}
	}
	type gradedSample struct {
		sample SealedSample
		record RunRecord
		answer Answer
	}
	var graded []gradedSample
	var ungraded int
	for _, sample := range mapping.Samples {
		answer, ok := answerBySample[sample.SampleID]
		if !ok || strings.TrimSpace(answer.Verdict) == "" {
			ungraded++
			continue
		}
		verdict := strings.ToLower(strings.TrimSpace(answer.Verdict))
		if !allowedVerdicts[verdict] {
			return Report{}, fmt.Errorf("sample %s: verdict %q must be accepted, changes_requested or wrong", sample.SampleID, answer.Verdict)
		}
		defect := strings.ToLower(strings.TrimSpace(answer.DefectClass))
		if !allowedDefects[defect] {
			return Report{}, fmt.Errorf("sample %s: defect_class %q is not a known class", sample.SampleID, answer.DefectClass)
		}
		answer.Verdict = verdict
		answer.DefectClass = defect
		record, ok := byRun[sample.RunID]
		if !ok {
			return Report{}, fmt.Errorf("sample %s: run record %s is missing", sample.SampleID, sample.RunID)
		}
		graded = append(graded, gradedSample{sample: sample, record: record, answer: answer})
	}
	if ungraded > 0 {
		return Report{}, fmt.Errorf("answer sheet has %d ungraded sample(s); grade every packet before reporting", ungraded)
	}
	report := Report{
		Schema: 1, Sweep: mapping.Sweep, Samples: len(mapping.Samples), Graded: len(graded),
		Arms: make(map[string]ArmStats), Splits: make(map[string]map[string]ArmStats),
		LessonUsage: make(map[string]int), Limits: ReportLimits,
	}
	overall := make(map[string]*accumulator)
	bySplit := make(map[string]map[string]*accumulator)
	cardAcc := make(map[string]map[string]*accumulator)
	cardMeta := make(map[string]Card)
	for _, item := range graded {
		card, ok := bundle.CardByID(item.sample.CardID)
		if ok {
			cardMeta[item.sample.CardID] = card
		}
		addAccumulator(overall, item.sample.Arm, item.answer, item.record)
		if bySplit[item.sample.Split] == nil {
			bySplit[item.sample.Split] = make(map[string]*accumulator)
		}
		addAccumulator(bySplit[item.sample.Split], item.sample.Arm, item.answer, item.record)
		if cardAcc[item.sample.CardID] == nil {
			cardAcc[item.sample.CardID] = make(map[string]*accumulator)
		}
		addAccumulator(cardAcc[item.sample.CardID], item.sample.Arm, item.answer, item.record)
		report.SpendUSD += item.record.SpendUSD
		report.TotalDurationMS += item.record.DurationMS
		if item.sample.Arm == "on" {
			for _, id := range item.record.LessonsInjected {
				report.LessonUsage[id]++
			}
		}
	}
	report.Arms = statsFromAccumulators(overall)
	for split, arms := range bySplit {
		report.Splits[split] = statsFromAccumulators(arms)
	}
	// Per-card rates.
	cardIDs := make([]string, 0, len(cardAcc))
	for id := range cardAcc {
		cardIDs = append(cardIDs, id)
	}
	sort.Strings(cardIDs)
	rates := make(map[string]map[string]float64)
	for _, id := range cardIDs {
		paired := CardPaired{CardID: id, Graded: make(map[string]int), Rates: make(map[string]float64)}
		if card, ok := cardMeta[id]; ok {
			paired.Group = card.Group
			paired.Split = card.Split
		}
		for arm, acc := range cardAcc[id] {
			paired.Graded[arm] = acc.graded
			if acc.graded > 0 {
				paired.Rates[arm] = float64(acc.accepted) / float64(acc.graded)
			}
			if rates[id] == nil {
				rates[id] = make(map[string]float64)
			}
			rates[id][arm] = paired.Rates[arm]
		}
		report.PerCard = append(report.PerCard, paired)
	}
	// Overall and split comparisons.
	report.Train = compareSplit("train", cardIDs, cardMeta, rates, report.Splits["train"])
	if heldStats, ok := report.Splits["held-out"]; ok {
		comparison := compareSplit("held-out", cardIDs, cardMeta, rates, heldStats)
		report.HeldOut = &comparison
	}
	return report, nil
}

type accumulator struct {
	graded, accepted, changes, wrong int
	defects                          map[string]int
	spend                            float64
	duration                         int64
}

func addAccumulator(target map[string]*accumulator, arm string, answer Answer, record RunRecord) {
	acc := target[arm]
	if acc == nil {
		acc = &accumulator{defects: make(map[string]int)}
		target[arm] = acc
	}
	acc.graded++
	switch answer.Verdict {
	case "accepted":
		acc.accepted++
	case "changes_requested":
		acc.changes++
	case "wrong":
		acc.wrong++
	}
	if answer.DefectClass != "" {
		acc.defects[answer.DefectClass]++
	}
	acc.spend += record.SpendUSD
	acc.duration += record.DurationMS
}

func statsFromAccumulators(accs map[string]*accumulator) map[string]ArmStats {
	out := make(map[string]ArmStats, len(accs))
	for arm, acc := range accs {
		stats := ArmStats{
			Graded: acc.graded, Accepted: acc.accepted, ChangesRequested: acc.changes,
			Wrong: acc.wrong, SpendUSD: acc.spend, TotalDurationMS: acc.duration,
			DefectClasses: acc.defects,
		}
		if acc.graded > 0 {
			stats.AcceptanceRate = float64(acc.accepted) / float64(acc.graded)
			stats.MeanSpendUSD = acc.spend / float64(acc.graded)
			stats.MeanDurationMS = acc.duration / int64(acc.graded)
		}
		stats.AcceptanceCI95 = wilsonInterval(acc.accepted, acc.graded)
		if len(stats.DefectClasses) == 0 {
			stats.DefectClasses = nil
		}
		out[arm] = stats
	}
	return out
}

func compareSplit(split string, cardIDs []string, cardMeta map[string]Card, rates map[string]map[string]float64, stats map[string]ArmStats) Comparison {
	var cards []string
	for _, id := range cardIDs {
		card, ok := cardMeta[id]
		if ok && card.Split == split {
			cards = append(cards, id)
		}
	}
	comparison := Comparison{}
	if stat, ok := stats["off"]; ok {
		comparison.OffAcceptance = stat.AcceptanceRate
	}
	if stat, ok := stats["on"]; ok {
		comparison.OnAcceptance = stat.AcceptanceRate
	}
	if stat, ok := stats["negative"]; ok {
		rate := stat.AcceptanceRate
		comparison.NegativeAcceptance = &rate
	}
	comparison.OnMinusOff = pairedDiff(cards, rates, "on", "off")
	if comparison.NegativeAcceptance != nil {
		negMinusOff := pairedDiff(cards, rates, "negative", "off")
		onMinusNeg := pairedDiff(cards, rates, "on", "negative")
		comparison.NegativeMinusOff = &negMinusOff
		comparison.OnMinusNegative = &onMinusNeg
	}
	return comparison
}

func pairedDiff(cards []string, rates map[string]map[string]float64, armA, armB string) DiffCI {
	var diffs []float64
	for _, card := range cards {
		byArm := rates[card]
		if byArm == nil {
			continue
		}
		a, okA := byArm[armA]
		b, okB := byArm[armB]
		if !okA || !okB {
			continue
		}
		diffs = append(diffs, a-b)
	}
	return PairedDiffCI(diffs, 5000, 1)
}

// PairedDiffCI returns the mean per-card difference and a bootstrap 95%
// confidence interval over cards. Cards are the resampling unit because
// repetitions of one card are not independent samples of the card population.
func PairedDiffCI(diffs []float64, resamples int, seed int64) DiffCI {
	if len(diffs) == 0 {
		return DiffCI{}
	}
	mean := 0.0
	for _, value := range diffs {
		mean += value
	}
	mean /= float64(len(diffs))
	if resamples <= 0 {
		resamples = 5000
	}
	rng := rand.New(rand.NewSource(seed))
	boot := make([]float64, resamples)
	for b := 0; b < resamples; b++ {
		total := 0.0
		for i := 0; i < len(diffs); i++ {
			total += diffs[rng.Intn(len(diffs))]
		}
		boot[b] = total / float64(len(diffs))
	}
	sort.Float64s(boot)
	lo := percentile(boot, 0.025)
	hi := percentile(boot, 0.975)
	return DiffCI{Mean: mean, CI95: [2]float64{lo, hi}, Cards: len(diffs)}
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	index := p * float64(len(sorted)-1)
	lower := int(math.Floor(index))
	upper := int(math.Ceil(index))
	if lower == upper {
		return sorted[lower]
	}
	weight := index - float64(lower)
	return sorted[lower]*(1-weight) + sorted[upper]*weight
}

func wilsonInterval(successes, total int) [2]float64 {
	if total == 0 {
		return [2]float64{0, 0}
	}
	const z = 1.959963984540054
	n := float64(total)
	p := float64(successes) / n
	denominator := 1 + z*z/n
	centre := (p + z*z/(2*n)) / denominator
	margin := z * math.Sqrt(p*(1-p)/n+z*z/(4*n*n)) / denominator
	return [2]float64{math.Max(0, centre-margin), math.Min(1, centre+margin)}
}

func readAnswerSheet(path string) ([]Answer, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open answer sheet: %w", err)
	}
	defer file.Close()
	rows, err := csv.NewReader(file).ReadAll()
	if err != nil {
		return nil, fmt.Errorf("parse answer sheet: %w", err)
	}
	if len(rows) < 1 {
		return nil, errors.New("answer sheet is empty")
	}
	header := make(map[string]int, len(rows[0]))
	for i, name := range rows[0] {
		header[strings.TrimSpace(name)] = i
	}
	for _, required := range []string{"sample_id", "card_id", "verdict", "defect_class", "notes"} {
		if _, ok := header[required]; !ok {
			return nil, fmt.Errorf("answer sheet missing column %q", required)
		}
	}
	answers := make([]Answer, 0, len(rows)-1)
	for line, row := range rows[1:] {
		if len(row) == 0 || allEmpty(row) {
			continue
		}
		get := func(name string) string {
			index := header[name]
			if index >= len(row) {
				return ""
			}
			return strings.TrimSpace(row[index])
		}
		answer := Answer{
			SampleID: get("sample_id"), CardID: get("card_id"),
			Verdict: get("verdict"), DefectClass: get("defect_class"), Notes: get("notes"),
		}
		if answer.SampleID == "" {
			return nil, fmt.Errorf("answer sheet row %d has no sample_id", line+2)
		}
		answers = append(answers, answer)
	}
	return answers, nil
}

func allEmpty(row []string) bool {
	for _, value := range row {
		if strings.TrimSpace(value) != "" {
			return false
		}
	}
	return true
}

// FormatReportMarkdown renders the report with the paired table and the
// scoped-limits paragraph.
func FormatReportMarkdown(report Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Golden-set report: %s\n\n", report.Sweep)
	fmt.Fprintf(&b, "Samples: %d graded of %d. Total spend: $%.4f. Total wall time: %.1f min.\n\n", report.Graded, report.Samples, report.SpendUSD, float64(report.TotalDurationMS)/60000.0)
	b.WriteString("## Overall by arm\n\n")
	b.WriteString("| Arm | Graded | Accepted | Changes requested | Wrong | Acceptance | 95% CI | Mean spend | Mean wall (s) |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | --- | ---: | ---: |\n")
	for _, arm := range sortedKeys(report.Arms) {
		stats := report.Arms[arm]
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d | %.3f | %.3f-%.3f | $%.4f | %.1f |\n",
			arm, stats.Graded, stats.Accepted, stats.ChangesRequested, stats.Wrong,
			stats.AcceptanceRate, stats.AcceptanceCI95[0], stats.AcceptanceCI95[1],
			stats.MeanSpendUSD, float64(stats.MeanDurationMS)/1000.0)
	}
	b.WriteString("\n## By split\n\n")
	b.WriteString("| Split | Arm | Graded | Acceptance | 95% CI | Defect classes |\n| --- | --- | ---: | ---: | --- | --- |\n")
	for _, split := range sortedKeys(report.Splits) {
		arms := report.Splits[split]
		for _, arm := range sortedKeys(arms) {
			stats := arms[arm]
			fmt.Fprintf(&b, "| %s | %s | %d | %.3f | %.3f-%.3f | %s |\n", split, arm, stats.Graded,
				stats.AcceptanceRate, stats.AcceptanceCI95[0], stats.AcceptanceCI95[1], formatDefects(stats.DefectClasses))
		}
	}
	b.WriteString("\n## Paired comparisons (per-card bootstrap 95% CI)\n\n")
	fmt.Fprintf(&b, "- Training on - off: %+.3f (95%% CI %+.3f to %+.3f, %d cards)\n",
		report.Train.OnMinusOff.Mean, report.Train.OnMinusOff.CI95[0], report.Train.OnMinusOff.CI95[1], report.Train.OnMinusOff.Cards)
	if report.Train.NegativeMinusOff != nil {
		fmt.Fprintf(&b, "- Training negative - off: %+.3f (95%% CI %+.3f to %+.3f, %d cards)\n",
			report.Train.NegativeMinusOff.Mean, report.Train.NegativeMinusOff.CI95[0], report.Train.NegativeMinusOff.CI95[1], report.Train.NegativeMinusOff.Cards)
	}
	if report.Train.OnMinusNegative != nil {
		fmt.Fprintf(&b, "- Training on - negative: %+.3f (95%% CI %+.3f to %+.3f, %d cards)\n",
			report.Train.OnMinusNegative.Mean, report.Train.OnMinusNegative.CI95[0], report.Train.OnMinusNegative.CI95[1], report.Train.OnMinusNegative.Cards)
	}
	if report.HeldOut != nil {
		fmt.Fprintf(&b, "- Held-out on - off: %+.3f (95%% CI %+.3f to %+.3f, %d cards)\n",
			report.HeldOut.OnMinusOff.Mean, report.HeldOut.OnMinusOff.CI95[0], report.HeldOut.OnMinusOff.CI95[1], report.HeldOut.OnMinusOff.Cards)
	}
	b.WriteString("\n## Lessons in the on arm\n\n")
	if len(report.LessonUsage) == 0 {
		b.WriteString("(none recorded)\n")
	} else {
		for _, id := range sortedKeysInt(report.LessonUsage) {
			fmt.Fprintf(&b, "- %s: %d runs\n", id, report.LessonUsage[id])
		}
	}
	b.WriteString("\n## Per-card results\n\n")
	b.WriteString("| Card | Group | Split | Graded off/on/negative | Rates off/on/negative |\n| --- | --- | --- | --- | --- |\n")
	for _, card := range report.PerCard {
		fmt.Fprintf(&b, "| %s | %s | %s | %s/%s/%s | %s/%s/%s |\n", card.CardID, card.Group, card.Split,
			formatCardGraded(card, "off"), formatCardGraded(card, "on"), formatCardGraded(card, "negative"),
			formatCardRate(card, "off"), formatCardRate(card, "on"), formatCardRate(card, "negative"))
	}
	b.WriteString("\n## Limits of this result\n\n")
	b.WriteString(ReportLimits + "\n")
	return b.String()
}

func formatCardGraded(card CardPaired, arm string) string {
	graded, ok := card.Graded[arm]
	if !ok {
		return "-"
	}
	return strconv.Itoa(graded)
}

func formatCardRate(card CardPaired, arm string) string {
	graded, ok := card.Graded[arm]
	if !ok || graded == 0 {
		return "-"
	}
	return fmt.Sprintf("%.3f", card.Rates[arm])
}

func formatDefects(defects map[string]int) string {
	if len(defects) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(defects))
	for key := range defects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+": "+strconv.Itoa(defects[key]))
	}
	return strings.Join(parts, ", ")
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedKeysInt(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
