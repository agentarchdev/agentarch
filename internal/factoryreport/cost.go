package factoryreport

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// CostSummary rolls up recorded model spend from run and leader-turn ledger
// entries. RecordedUSD sums only known readings; rows without a priced reading
// are listed under SpendNotReported instead of being silently counted as zero.
type CostSummary struct {
	RecordedUSD            float64            `json:"recorded_usd"`
	BudgetedUSD            float64            `json:"budgeted_usd"`
	KnownRuns              int                `json:"known_runs"`
	NotReportedRuns        int                `json:"not_reported_runs"`
	KnownLeaderTurns       int                `json:"known_leader_turns"`
	NotReportedLeaderTurns int                `json:"not_reported_leader_turns"`
	CostPerMergedPRUSD     *float64           `json:"cost_per_merged_pr_usd,omitempty"`
	ByRun                  []RunCost          `json:"by_run,omitempty"`
	ByCard                 []CardCost         `json:"by_card,omitempty"`
	ByMergedPR             []MergedPRCost     `json:"by_merged_pr,omitempty"`
	SpendNotReported       []SpendNotReported `json:"spend_not_reported,omitempty"`
}

// RunCost is one run's recorded spend. SpendKnown false means the run has no
// priced reading yet; its row is also listed in SpendNotReported.
type RunCost struct {
	RunID       string  `json:"run_id"`
	CardKey     string  `json:"card_key,omitempty"`
	Kind        string  `json:"kind,omitempty"`
	Status      string  `json:"status,omitempty"`
	BudgetUSD   float64 `json:"budget_usd,omitempty"`
	SpendUSD    float64 `json:"spend_usd"`
	SpendKnown  bool    `json:"spend_known"`
	SpendSource string  `json:"spend_source,omitempty"`
}

// CardCost is the sum of one card's runs (including children and follow-ups)
// and its leader turns. SpendKnown is false when any contributing row is not
// yet priced.
type CardCost struct {
	CardKey        string  `json:"card_key"`
	RunSpendUSD    float64 `json:"run_spend_usd"`
	LeaderSpendUSD float64 `json:"leader_spend_usd"`
	TotalUSD       float64 `json:"total_usd"`
	Runs           int     `json:"runs"`
	LeaderTurns    int     `json:"leader_turns"`
	SpendKnown     bool    `json:"spend_known"`
}

// MergedPRCost is the cost of the card or linked runs that produced one merged
// pull request. SpendKnown is false when a contributing row has no priced
// reading yet.
type MergedPRCost struct {
	Repository string  `json:"repository"`
	Number     int64   `json:"number"`
	CardKey    string  `json:"card_key,omitempty"`
	TotalUSD   float64 `json:"total_usd"`
	SpendKnown bool    `json:"spend_known"`
}

// SpendNotReported names one run or leader turn whose spend log or key total
// was not available when the report was built.
type SpendNotReported struct {
	Kind    string `json:"kind"`
	RunID   string `json:"run_id,omitempty"`
	CardKey string `json:"card_key,omitempty"`
	Stage   string `json:"stage,omitempty"`
	Turn    int    `json:"turn,omitempty"`
	Note    string `json:"note"`
}

type leaderSpendSample struct {
	CardKey     string
	Stage       string
	Turn        int
	SpendUSD    float64
	SpendKnown  bool
	SpendSource string
}

type cardCostAcc struct {
	RunSpendUSD    float64
	LeaderSpendUSD float64
	Runs           int
	LeaderTurns    int
	Unknown        bool
}

type mergedPRMargin struct {
	repository string
	number     int64
	at         time.Time
	cardKey    string
	runID      string
}

func computeCost(q Query, snapshot Snapshot) CostSummary {
	inWindow := func(at time.Time) bool {
		return !at.Before(q.Since) && at.Before(q.Until)
	}

	sampleByRun := make(map[string]RunSample, len(snapshot.Runs))
	for _, run := range snapshot.Runs {
		sampleByRun[run.RunID] = run
	}

	spendDecisionByRun := map[string]DecisionSample{}
	leaderSamples := make([]leaderSpendSample, 0)
	prRunIDs := map[string]map[string]bool{}
	prCardKeys := map[string]map[string]bool{}
	mergedPRs := map[string]mergedPRMargin{}
	mergeCardKeys := map[string]map[string]bool{}
	for _, d := range snapshot.Decisions {
		prKey := ""
		if repo := strings.ToLower(strings.TrimSpace(d.PullRequestRepo)); repo != "" && d.PullRequestNumber > 0 {
			prKey = repo + "#" + strconv.FormatInt(d.PullRequestNumber, 10)
			if d.RunID != "" {
				addString(prRunIDs, prKey, d.RunID)
			}
			if d.CardKey != "" {
				addString(prCardKeys, prKey, d.CardKey)
			}
		}
		at := d.OccurredAt.UTC()
		switch d.Kind {
		case "run_spend_recorded":
			if !inWindow(at) || d.RunID == "" {
				continue
			}
			spendDecisionByRun[d.RunID] = d
		case "leader_turn_recorded":
			if !inWindow(at) {
				continue
			}
			leaderSamples = append(leaderSamples, leaderSpendSample{
				CardKey:     strings.TrimSpace(d.CardKey),
				Stage:       stringOutcome(d.Outcome, "stage"),
				Turn:        intOutcome(d.Outcome, "turn"),
				SpendUSD:    floatOutcome(d.Outcome, "spend_usd"),
				SpendKnown:  boolOutcome(d.Outcome, "spend_known"),
				SpendSource: stringOutcome(d.Outcome, "spend_source"),
			})
		case "card_failed":
			if !inWindow(at) || prKey == "" || stringOutcome(d.Outcome, "reason") != "PR was merged" {
				continue
			}
			if existing, ok := mergedPRs[prKey]; !ok || at.Before(existing.at) {
				mergedPRs[prKey] = mergedPRMargin{
					repository: strings.TrimSpace(d.PullRequestRepo),
					number:     d.PullRequestNumber,
					at:         at,
					cardKey:    strings.TrimSpace(d.CardKey),
					runID:      strings.TrimSpace(d.RunID),
				}
			}
			if d.CardKey != "" {
				addString(mergeCardKeys, prKey, d.CardKey)
			}
		}
	}

	runIDs := map[string]bool{}
	for _, run := range snapshot.Runs {
		if terminalStatus(strings.TrimSpace(run.Status)) {
			runIDs[run.RunID] = true
		}
	}
	for runID := range spendDecisionByRun {
		runIDs[runID] = true
	}

	runCosts := make([]RunCost, 0, len(runIDs))
	runCostByID := make(map[string]RunCost, len(runIDs))
	cardAcc := map[string]*cardCostAcc{}
	summary := CostSummary{}
	for runID := range runIDs {
		sample, hasSample := sampleByRun[runID]
		decision, hasSpend := spendDecisionByRun[runID]
		row := RunCost{RunID: runID}
		if hasSample {
			row.CardKey = strings.TrimSpace(sample.CardKey)
			row.Kind = strings.TrimSpace(sample.Kind)
			row.Status = strings.TrimSpace(sample.Status)
			row.BudgetUSD = sample.BudgetUSD
		}
		if hasSpend {
			if cardKey := strings.TrimSpace(decision.CardKey); cardKey != "" {
				row.CardKey = cardKey
			}
			if row.Status == "" {
				row.Status = stringOutcome(decision.Outcome, "status")
			}
			if row.BudgetUSD == 0 {
				row.BudgetUSD = floatOutcome(decision.Outcome, "budget_usd")
			}
			row.SpendUSD = floatOutcome(decision.Outcome, "spend_usd")
			row.SpendKnown = boolOutcome(decision.Outcome, "spend_known")
			row.SpendSource = stringOutcome(decision.Outcome, "spend_source")
		}
		summary.BudgetedUSD += row.BudgetUSD
		if row.SpendKnown {
			summary.RecordedUSD += row.SpendUSD
			summary.KnownRuns++
		} else {
			row.SpendUSD = 0
			summary.NotReportedRuns++
			summary.SpendNotReported = append(summary.SpendNotReported, SpendNotReported{
				Kind:    "run",
				RunID:   row.RunID,
				CardKey: row.CardKey,
				Note:    "spend not yet reported",
			})
		}
		runCosts = append(runCosts, row)
		runCostByID[row.RunID] = row
		if row.CardKey != "" {
			acc := cardAcc[row.CardKey]
			if acc == nil {
				acc = &cardCostAcc{}
				cardAcc[row.CardKey] = acc
			}
			acc.Runs++
			if row.SpendKnown {
				acc.RunSpendUSD += row.SpendUSD
			} else {
				acc.Unknown = true
			}
		}
	}
	sort.Slice(runCosts, func(i, j int) bool { return runCosts[i].RunID < runCosts[j].RunID })
	summary.ByRun = runCosts

	for _, turn := range leaderSamples {
		if turn.SpendKnown {
			summary.RecordedUSD += turn.SpendUSD
			summary.KnownLeaderTurns++
		} else {
			summary.NotReportedLeaderTurns++
			summary.SpendNotReported = append(summary.SpendNotReported, SpendNotReported{
				Kind:    "leader_turn",
				CardKey: turn.CardKey,
				Stage:   turn.Stage,
				Turn:    turn.Turn,
				Note:    "spend not yet reported",
			})
		}
		if turn.CardKey != "" {
			acc := cardAcc[turn.CardKey]
			if acc == nil {
				acc = &cardCostAcc{}
				cardAcc[turn.CardKey] = acc
			}
			acc.LeaderTurns++
			if turn.SpendKnown {
				acc.LeaderSpendUSD += turn.SpendUSD
			} else {
				acc.Unknown = true
			}
		}
	}

	cardKeys := make([]string, 0, len(cardAcc))
	for cardKey := range cardAcc {
		cardKeys = append(cardKeys, cardKey)
	}
	sort.Strings(cardKeys)
	for _, cardKey := range cardKeys {
		acc := cardAcc[cardKey]
		summary.ByCard = append(summary.ByCard, CardCost{
			CardKey:        cardKey,
			RunSpendUSD:    acc.RunSpendUSD,
			LeaderSpendUSD: acc.LeaderSpendUSD,
			TotalUSD:       acc.RunSpendUSD + acc.LeaderSpendUSD,
			Runs:           acc.Runs,
			LeaderTurns:    acc.LeaderTurns,
			SpendKnown:     !acc.Unknown,
		})
	}

	mergedKeys := make([]string, 0, len(mergedPRs))
	for key := range mergedPRs {
		mergedKeys = append(mergedKeys, key)
	}
	sort.Slice(mergedKeys, func(i, j int) bool {
		a, b := mergedPRs[mergedKeys[i]], mergedPRs[mergedKeys[j]]
		ra, rb := strings.ToLower(a.repository), strings.ToLower(b.repository)
		if ra != rb {
			return ra < rb
		}
		return a.number < b.number
	})
	allMergedKnown := len(mergedKeys) > 0
	mergedTotal := 0.0
	for _, key := range mergedKeys {
		info := mergedPRs[key]
		cards := map[string]bool{}
		for cardKey := range mergeCardKeys[key] {
			cards[cardKey] = true
		}
		for cardKey := range prCardKeys[key] {
			cards[cardKey] = true
		}
		if info.cardKey != "" {
			cards[info.cardKey] = true
		}
		for runID := range prRunIDs[key] {
			if row, ok := runCostByID[runID]; ok && row.CardKey != "" {
				cards[row.CardKey] = true
			}
		}
		if info.runID != "" {
			if row, ok := runCostByID[info.runID]; ok && row.CardKey != "" {
				cards[row.CardKey] = true
			}
		}
		row := MergedPRCost{
			Repository: strings.TrimSpace(info.repository),
			Number:     info.number,
			SpendKnown: true,
		}
		if len(cards) > 0 {
			names := make([]string, 0, len(cards))
			for cardKey := range cards {
				names = append(names, cardKey)
			}
			sort.Strings(names)
			row.CardKey = names[0]
			for _, cardKey := range names {
				acc, ok := cardAcc[cardKey]
				if !ok || acc.Unknown {
					row.SpendKnown = false
				}
				if ok {
					row.TotalUSD += acc.RunSpendUSD + acc.LeaderSpendUSD
				}
			}
		} else {
			runIDs := prRunIDs[key]
			if len(runIDs) == 0 {
				row.SpendKnown = false
			}
			for runID := range runIDs {
				runRow, ok := runCostByID[runID]
				if !ok || !runRow.SpendKnown {
					row.SpendKnown = false
				}
				if ok {
					row.TotalUSD += runRow.SpendUSD
				}
			}
		}
		if !row.SpendKnown {
			allMergedKnown = false
		}
		mergedTotal += row.TotalUSD
		summary.ByMergedPR = append(summary.ByMergedPR, row)
	}
	if len(summary.ByMergedPR) > 0 && allMergedKnown {
		avg := mergedTotal / float64(len(summary.ByMergedPR))
		summary.CostPerMergedPRUSD = &avg
	}

	sort.Slice(summary.SpendNotReported, func(i, j int) bool {
		a, b := summary.SpendNotReported[i], summary.SpendNotReported[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.RunID != b.RunID {
			return a.RunID < b.RunID
		}
		if a.CardKey != b.CardKey {
			return a.CardKey < b.CardKey
		}
		if a.Stage != b.Stage {
			return a.Stage < b.Stage
		}
		return a.Turn < b.Turn
	})
	return summary
}

func addString(m map[string]map[string]bool, key, value string) {
	if m[key] == nil {
		m[key] = map[string]bool{}
	}
	m[key][value] = true
}

func floatOutcome(outcome map[string]any, key string) float64 {
	if outcome == nil {
		return 0
	}
	switch value := outcome[key].(type) {
	case float64:
		return value
	case float32:
		return float64(value)
	case int:
		return float64(value)
	case int64:
		return float64(value)
	default:
		return 0
	}
}
