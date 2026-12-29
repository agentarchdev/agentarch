package httpapi

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/credscan"
	"github.com/agentarchdev/agentarch/internal/handoff"
	"github.com/agentarchdev/agentarch/internal/ledger"
	"github.com/agentarchdev/agentarch/internal/runs"
)

type runLogsResponse struct {
	RunID      string `json:"run_id"`
	PodName    string `json:"pod_name"`
	Mode       string `json:"mode"`
	LimitBytes int64  `json:"limit_bytes"`
	Truncated  bool   `json:"truncated"`
	Text       string `json:"text"`
}

const (
	defaultRunLogBytes = 64 << 10
	maxRunLogBytes     = 1 << 20
)

func (h *handlers) runLogsFor(ctx context.Context, runID, mode string, limitBytes int64) (runLogsResponse, error) {
	runID = strings.TrimSpace(runID)
	if runID == "" || len(runID) > 200 {
		return runLogsResponse{}, errors.New("run_id is required and must be at most 200 characters")
	}
	if h.deps.Projection == nil {
		return runLogsResponse{}, errors.New("the run projection is not configured")
	}
	if h.deps.RunLogs == nil {
		return runLogsResponse{}, errors.New("the run log reader is not configured")
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "tail"
	}
	if mode != "tail" && mode != "head" {
		return runLogsResponse{}, errors.New("mode must be tail or head")
	}
	if limitBytes == 0 {
		limitBytes = defaultRunLogBytes
	}
	if limitBytes < 1 || limitBytes > maxRunLogBytes {
		return runLogsResponse{}, errors.New("limit_bytes must be between 1 and 1048576")
	}
	run, err := h.deps.Projection.Get(ctx, runID)
	if err != nil {
		return runLogsResponse{}, err
	}
	pod := strings.TrimSpace(run.PodName)
	if pod == "" {
		return runLogsResponse{}, errors.New("run has no pod yet")
	}
	var chunk handoff.LogChunk
	if mode == "head" {
		chunk, err = h.deps.RunLogs.Head(ctx, pod, limitBytes)
	} else {
		chunk, err = h.deps.RunLogs.Tail(ctx, pod, limitBytes)
	}
	if err != nil {
		return runLogsResponse{}, err
	}
	return runLogsResponse{
		RunID:      run.ID,
		PodName:    pod,
		Mode:       mode,
		LimitBytes: limitBytes,
		Truncated:  chunk.Truncated,
		Text:       credscan.Redact(chunk.Text),
	}, nil
}

type runCostResponse struct {
	RunID         string     `json:"run_id"`
	Workspace     string     `json:"workspace,omitempty"`
	CardKey       string     `json:"card_key,omitempty"`
	Kind          string     `json:"kind,omitempty"`
	Status        string     `json:"status,omitempty"`
	BudgetUSD     float64    `json:"budget_usd,omitempty"`
	SpendUSD      float64    `json:"spend_usd"`
	SpendKnown    bool       `json:"spend_known"`
	SpendSource   string     `json:"spend_source,omitempty"`
	SpendRecorded *time.Time `json:"spend_recorded_at,omitempty"`
	LedgerEntryID string     `json:"ledger_entry_id,omitempty"`
}

func (h *handlers) runCostFor(ctx context.Context, runID string) (runCostResponse, error) {
	runID = strings.TrimSpace(runID)
	if runID == "" || len(runID) > 200 {
		return runCostResponse{}, errors.New("run_id is required and must be at most 200 characters")
	}
	if h.deps.Projection == nil {
		return runCostResponse{}, errors.New("the run projection is not configured")
	}
	if h.deps.Decisions == nil {
		return runCostResponse{}, errors.New("the decision ledger is not configured")
	}
	run, err := h.deps.Projection.Get(ctx, runID)
	if err != nil {
		return runCostResponse{}, err
	}
	view := runs.ViewOf(run)
	response := runCostResponse{
		RunID:     run.ID,
		Workspace: view.WorkspaceID,
		CardKey:   view.CardKey,
		Kind:      view.Kind,
		Status:    string(run.Status),
		BudgetUSD: run.BudgetUSD,
	}
	list, err := h.listDecisionsFor(ctx, ledger.Filter{RunID: runID, Limit: 200})
	if err != nil {
		return runCostResponse{}, err
	}
	for _, entry := range list.Entries {
		if entry.Kind != "run_spend_recorded" {
			continue
		}
		outcome, _ := entry.Outcome.(map[string]any)
		response.SpendKnown = outcomeBool(outcome, "spend_known")
		response.SpendUSD = outcomeFloat(outcome, "spend_usd")
		response.SpendSource = outcomeString(outcome, "spend_source")
		at := entry.OccurredAt
		response.SpendRecorded = &at
		response.LedgerEntryID = entry.ID
	}
	return response, nil
}

func outcomeBool(outcome map[string]any, key string) bool {
	value, _ := outcome[key].(bool)
	return value
}

func outcomeString(outcome map[string]any, key string) string {
	value, _ := outcome[key].(string)
	return value
}

func outcomeFloat(outcome map[string]any, key string) float64 {
	switch value := outcome[key].(type) {
	case float64:
		return value
	case int:
		return float64(value)
	case int64:
		return float64(value)
	case string:
		parsed, _ := strconv.ParseFloat(strings.TrimSpace(value), 64)
		return parsed
	default:
		return 0
	}
}
