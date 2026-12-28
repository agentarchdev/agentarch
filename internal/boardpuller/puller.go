// Package boardpuller implements the optional cross-card priority puller.
//
// The puller lists configured backlog columns, orders eligible cards by
// priority, acquires each card's durable claim, and signals the card workflow
// with a system-owned column event. It never creates runs, keys, or human
// approvals: the card workflow and run creation policy stay the only path that
// starts work.
package boardpuller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agentarchdev/agentarch/internal/board"
	"github.com/agentarchdev/agentarch/internal/boardroute"
	"github.com/agentarchdev/agentarch/internal/cardclaim"
	"github.com/agentarchdev/agentarch/internal/cardref"
	"github.com/agentarchdev/agentarch/internal/cardworkflow"
	"github.com/agentarchdev/agentarch/internal/factory"
	"github.com/agentarchdev/agentarch/internal/principal"
	"github.com/agentarchdev/agentarch/internal/runs"
)

// Defaults for the periodic sweep.
const (
	DefaultInterval    = 30 * time.Second
	DefaultLease       = 5 * time.Minute
	DefaultMaxPerSweep = 20
	signalMemoryTTL    = 10 * time.Minute
)

// ClaimStore is the claim fence the puller needs. cardclaim.Store satisfies it.
type ClaimStore interface {
	Acquire(ctx context.Context, req cardclaim.AcquireRequest) (cardclaim.Claim, error)
	Release(ctx context.Context, req cardclaim.ReleaseRequest) (cardclaim.Claim, error)
}

// ClaimLookup is the optional read the puller uses to skip a card that already
// has a live claim (another worker's or its own from a previous sweep).
// cardclaim.Store's SQL implementation provides it.
type ClaimLookup interface {
	FindClaim(ctx context.Context, cardKey string) (cardclaim.Claim, bool, error)
}

// Starter delivers the synthetic column event to a card workflow.
type Starter interface {
	SignalWithStart(ctx context.Context, in cardworkflow.Input, event cardworkflow.CardEvent) error
}

// BoardResolver resolves a workspace's board adapter.
type BoardResolver func(ctx context.Context, workspace string) (board.Board, error)

// RunStore supplies live runs for the capacity check. runs.Store satisfies it.
type RunStore interface {
	All(ctx context.Context) ([]runs.Run, error)
}

// Config configures one puller. The worker is only started when the platform
// flag is on; a zero Config still sweeps nothing without a Route index.
type Config struct {
	Routes       *boardroute.Index
	Boards       BoardResolver
	Claims       ClaimStore
	Starter      Starter
	Runs         RunStore
	Repositories map[string][]string
	Logger       *slog.Logger
	Interval     time.Duration
	Lease        time.Duration
	MaxPerSweep  int
	// InstanceID names this puller in claim holders. Empty generates one, so
	// two replicas never share a holder and serialize on Acquire.
	InstanceID string
	Now        func() time.Time
}

// Puller periodically selects backlog cards in priority order.
type Puller struct {
	routes       *boardroute.Index
	boards       BoardResolver
	claims       ClaimStore
	starter      Starter
	runs         RunStore
	repositories map[string][]string
	logger       *slog.Logger
	interval     time.Duration
	lease        time.Duration
	maxPerSweep  int
	instanceID   string
	now          func() time.Time
	signaled     map[string]time.Time
}

// New builds a puller with defaults applied.
func New(cfg Config) *Puller {
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	lease := cfg.Lease
	if lease <= 0 {
		lease = DefaultLease
	}
	maxPerSweep := cfg.MaxPerSweep
	if maxPerSweep <= 0 {
		maxPerSweep = DefaultMaxPerSweep
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	instanceID := strings.TrimSpace(cfg.InstanceID)
	if instanceID == "" {
		instanceID = newInstanceID()
	}
	return &Puller{
		routes: cfg.Routes, boards: cfg.Boards, claims: cfg.Claims,
		starter: cfg.Starter, runs: cfg.Runs, repositories: cfg.Repositories,
		logger: cfg.Logger, interval: interval, lease: lease,
		maxPerSweep: maxPerSweep, instanceID: instanceID, now: now,
		signaled: map[string]time.Time{},
	}
}

// Interval returns the configured sweep interval.
func (p *Puller) Interval() time.Duration {
	if p == nil || p.interval <= 0 {
		return DefaultInterval
	}
	return p.interval
}

// Run sweeps until ctx is canceled.
func (p *Puller) Run(ctx context.Context) {
	if p == nil || p.routes == nil || p.boards == nil || p.claims == nil || p.starter == nil {
		return
	}
	sweep := func() {
		if err := p.SweepOnce(ctx); err != nil && ctx.Err() == nil && p.logger != nil {
			p.logger.Warn("backlog puller sweep failed", "error", err)
		}
	}
	sweep()
	ticker := time.NewTicker(p.Interval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweep()
		}
	}
}

// SweepOnce runs one bounded sweep over every routed workspace. Per-card
// failures are logged and left for the next sweep; board-level failures are
// joined into the returned error after the other workspaces have been tried.
func (p *Puller) SweepOnce(ctx context.Context) error {
	if p == nil || p.routes == nil || p.boards == nil || p.claims == nil || p.starter == nil {
		return errors.New("boardpuller: routes, boards, claims, and starter are required")
	}
	var errs []error
	for _, entry := range p.routes.Entries() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if len(entry.PullColumns) == 0 {
			continue
		}
		if err := p.sweepEntry(ctx, entry); err != nil {
			errs = append(errs, fmt.Errorf("workspace %s: %w", entry.Workspace, err))
		}
	}
	return errors.Join(errs...)
}

type candidate struct {
	item  board.WorkItem
	stage factory.SquadStage
}

func (p *Puller) sweepEntry(ctx context.Context, entry boardroute.Entry) error {
	adapter, err := p.boards(ctx, entry.Workspace)
	if err != nil {
		return err
	}
	lister, ok := adapter.(board.ItemLister)
	if !ok {
		return errors.New("board adapter does not support item listing")
	}
	allowedRepos := repositoryAllowList(p.repositories[entry.Workspace])
	if len(allowedRepos) == 0 {
		return nil
	}
	anchor := ""
	for _, repo := range p.repositories[entry.Workspace] {
		if trimmed := strings.TrimSpace(repo); trimmed != "" {
			anchor = trimmed
			break
		}
	}
	items, err := lister.ListItems(ctx, anchor, entry.ProjectNumber, entry.PullColumns)
	if err != nil {
		return err
	}
	pullColumns := make(map[string]bool, len(entry.PullColumns))
	for _, column := range entry.PullColumns {
		pullColumns[column] = true
	}
	stages := make(map[string]factory.SquadStage)
	if entry.Squad != nil {
		for _, stage := range entry.Squad.Stages {
			stages[stage.Column] = stage
		}
	}
	seen := make(map[string]bool, len(items))
	candidates := make([]candidate, 0, len(items))
	for _, item := range items {
		if item.Draft || item.Ref.Item == "" || !pullColumns[item.Column] || seen[item.Ref.Item] {
			continue
		}
		repo := strings.ToLower(strings.TrimSpace(item.Repository))
		if repo == "" || !allowedRepos[repo] {
			continue
		}
		stage, ok := stages[item.Column]
		if !ok || !pullableAction(stage.Action) {
			continue
		}
		seen[item.Ref.Item] = true
		candidates = append(candidates, candidate{item: item, stage: stage})
	}
	sortCandidates(candidates)

	counts, err := p.liveCounts(ctx, entry.Workspace)
	if err != nil {
		return err
	}
	maxRuns, maxRepo, reserved := entry.Policy.ConcurrencyLimits()
	limits := runs.ConcurrencyLimits{MaxRuns: maxRuns, MaxRunsPerRepository: maxRepo, ReservedVerifyRuns: reserved}
	pulled := 0
	for _, candidate := range candidates {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if pulled >= p.maxPerSweep {
			break
		}
		if !hasCapacity(candidate, counts, limits) {
			continue
		}
		if p.pullCard(ctx, entry, candidate) {
			pulled++
			addLive(counts, candidate)
		}
	}
	return nil
}

func (p *Puller) pullCard(ctx context.Context, entry boardroute.Entry, cand candidate) bool {
	now := p.now().UTC()
	card := cardworkflow.CardRef{Workspace: entry.Workspace, Project: entry.ProjectNumber, Item: cand.item.Ref.Item}
	cardKey := card.Key()
	if last, ok := p.signaled[cardKey]; ok && now.Sub(last) < signalMemoryTTL {
		return false
	}
	if lookup, ok := p.claims.(ClaimLookup); ok {
		existing, found, err := lookup.FindClaim(ctx, cardKey)
		if err != nil {
			if p.logger != nil {
				p.logger.Warn("backlog puller claim lookup failed", "card", cardKey, "error", err)
			}
			return false
		}
		if found && existing.Active(now) {
			return false
		}
	}
	holder := cardclaim.Holder{Kind: "puller", ID: p.instanceID}
	claim, err := p.claims.Acquire(ctx, cardclaim.AcquireRequest{
		Card:     cardref.Ref{Workspace: entry.Workspace, Project: entry.ProjectNumber, Item: cand.item.Ref.Item},
		Provider: "github", CardURL: cand.item.URL, ClaimID: cardKey,
		Holder: holder,
		Requester: cardclaim.Requester{
			Kind: principal.KindSystem, ID: "agentarch-puller",
			Login: "agentarch-puller", ActorType: principal.ActorSystem,
			Resolution: principal.ResolutionSystem,
		},
		Lease: p.lease, Now: now,
		IssueNodeID: cand.item.ContentID, IssueRepo: cand.item.Repository, IssueURL: cand.item.URL,
	})
	if err != nil {
		if errors.Is(err, cardclaim.ErrHeld) {
			return false
		}
		if p.logger != nil {
			p.logger.Warn("backlog puller claim failed",
				"card", cardKey, "workspace", entry.Workspace, "error", err)
		}
		return false
	}
	event := pullEvent(cand.item, now)
	if err := p.starter.SignalWithStart(ctx, entry.CardInput(card), event); err != nil {
		if p.logger != nil {
			p.logger.Warn("backlog puller signal failed",
				"card", cardKey, "workspace", entry.Workspace, "error", err)
		}
		p.releaseClaim(context.WithoutCancel(ctx), cardKey, claim, holder)
		return false
	}
	p.releaseClaim(context.WithoutCancel(ctx), cardKey, claim, holder)
	p.rememberSignal(cardKey, event.DeliveryID, now)
	if p.logger != nil {
		p.logger.Info("backlog puller started card",
			"card", cardKey, "workspace", entry.Workspace, "column", cand.item.Column,
			"priority", cand.item.Priority)
	}
	return true
}

func (p *Puller) releaseClaim(ctx context.Context, cardKey string, claim cardclaim.Claim, holder cardclaim.Holder) {
	if _, err := p.claims.Release(ctx, cardclaim.ReleaseRequest{
		CardKey: cardKey, ClaimID: claim.ClaimID, Holder: holder,
		FencingToken: claim.FencingToken, Now: p.now().UTC(),
	}); err != nil && p.logger != nil {
		p.logger.Warn("backlog puller claim release failed", "card", cardKey, "error", err)
	}
}

func (p *Puller) rememberSignal(cardKey, _ string, now time.Time) {
	if p.signaled == nil {
		p.signaled = map[string]time.Time{}
	}
	if len(p.signaled) > 1000 {
		for key, at := range p.signaled {
			if now.Sub(at) >= signalMemoryTTL {
				delete(p.signaled, key)
			}
		}
	}
	p.signaled[cardKey] = now
}

func newInstanceID() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return "puller-" + hex.EncodeToString(raw[:])
	}
	return "puller-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

func pullEvent(item board.WorkItem, now time.Time) cardworkflow.CardEvent {
	base := strings.Join([]string{
		item.Ref.Item, item.Column, item.UpdatedAt.UTC().Format(time.RFC3339Nano), item.Priority,
	}, "\x00")
	sum := sha256.Sum256([]byte(base))
	digest := hex.EncodeToString(sum[:])
	return cardworkflow.CardEvent{
		DeliveryID:    "pull:" + digest[:32],
		Kind:          cardworkflow.EventPull,
		To:            item.Column,
		Actor:         "agentarch-puller",
		ActorType:     "Bot",
		OccurredAt:    now,
		ContentNodeID: item.ContentID,
		Event:         "backlog_pull",
		Action:        "pulled",
		PayloadDigest: digest,
		Principal:     principal.System("agentarch-puller"),
	}
}

func pullableAction(action string) bool {
	switch action {
	case factory.SquadActionAgent, factory.SquadActionLeader, factory.SquadActionVerify, factory.SquadActionWorkflow:
		return true
	default:
		return false
	}
}

func repositoryAllowList(repos []string) map[string]bool {
	out := make(map[string]bool, len(repos))
	for _, repo := range repos {
		if name := strings.ToLower(strings.TrimSpace(repo)); name != "" {
			out[name] = true
		}
	}
	return out
}

func sortCandidates(candidates []candidate) {
	sort.SliceStable(candidates, func(i, j int) bool {
		ri, oki := priorityRank(candidates[i].item.Priority)
		rj, okj := priorityRank(candidates[j].item.Priority)
		switch {
		case oki && okj && ri != rj:
			return ri < rj
		case oki != okj:
			return oki
		}
		ci, cj := candidates[i].item.CreatedAt, candidates[j].item.CreatedAt
		if !ci.Equal(cj) {
			if ci.IsZero() {
				return false
			}
			if cj.IsZero() {
				return true
			}
			return ci.Before(cj)
		}
		return candidates[i].item.Ref.Item < candidates[j].item.Ref.Item
	})
}

func priorityRank(raw string) (int, bool) {
	value := strings.ToLower(strings.TrimSpace(raw))
	value = strings.TrimPrefix(value, "priority:")
	value = strings.TrimSpace(value)
	switch value {
	case "urgent", "critical", "highest", "high", "p0":
		if value == "high" {
			return 0, true
		}
		if strings.HasPrefix(value, "p") && value != "priority" {
			if n, err := strconv.Atoi(strings.TrimPrefix(value, "p")); err == nil && n >= 0 && n <= 9 {
				return n, true
			}
		}
		return 0, true
	case "medium", "normal":
		return 5, true
	case "low":
		return 9, true
	}
	if strings.HasPrefix(value, "p") {
		if n, err := strconv.Atoi(strings.TrimPrefix(value, "p")); err == nil && n >= 0 && n <= 9 {
			return n, true
		}
	}
	if n, err := strconv.Atoi(value); err == nil && n >= 0 && n <= 99 {
		return n, true
	}
	return math.MaxInt, false
}

type capacityCounts struct {
	total     int
	nonVerify int
	byRepo    map[string]int
}

func (p *Puller) liveCounts(ctx context.Context, workspace string) (*capacityCounts, error) {
	out := &capacityCounts{byRepo: map[string]int{}}
	if p.runs == nil {
		return out, nil
	}
	all, err := p.runs.All(ctx)
	if err != nil {
		return nil, err
	}
	for _, run := range all {
		if run.WorkspaceID != workspace || !liveStatus(run.Status) {
			continue
		}
		out.total++
		if run.Definition.Kind != "verify" {
			out.nonVerify++
		}
		if repo := strings.ToLower(strings.TrimSpace(run.Repository)); repo != "" {
			out.byRepo[repo]++
		}
	}
	return out, nil
}

func liveStatus(status runs.Status) bool {
	switch status {
	case runs.StatusPending, runs.StatusRunning, runs.StatusWaitingForApproval:
		return true
	default:
		return false
	}
}

func hasCapacity(cand candidate, counts *capacityCounts, limits runs.ConcurrencyLimits) bool {
	kind := "coding"
	if cand.stage.Action == factory.SquadActionVerify {
		kind = "verify"
	}
	if limits.MaxRuns > 0 {
		if kind == "verify" {
			if counts.total >= limits.MaxRuns {
				return false
			}
		} else {
			capRuns := limits.MaxRuns - limits.ReservedVerifyRuns
			if capRuns <= 0 || counts.nonVerify >= capRuns {
				return false
			}
		}
	}
	if limits.MaxRunsPerRepository > 0 {
		repo := strings.ToLower(strings.TrimSpace(cand.item.Repository))
		if repo != "" && counts.byRepo[repo] >= limits.MaxRunsPerRepository {
			return false
		}
	}
	return true
}

func addLive(counts *capacityCounts, cand candidate) {
	counts.total++
	if cand.stage.Action != factory.SquadActionVerify {
		counts.nonVerify++
	}
	if repo := strings.ToLower(strings.TrimSpace(cand.item.Repository)); repo != "" {
		counts.byRepo[repo]++
	}
}
