package main

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/renezander030/draftcat/internal/config"
	statestore "github.com/renezander030/draftcat/internal/state"
)

// BudgetTracker shares the daily ledger and admission gate, while each run owns
// its pipeline totals. Cost caps remain stop thresholds checked between calls.
type BudgetTracker struct {
	mu       sync.Mutex
	gateOnce sync.Once
	gate     chan struct{}
	parent   *BudgetTracker
	store    *statestore.StateStore
	stateErr error
	// readFailed marks a stateErr that came from reading the ledger. The next
	// successful read clears it; a failed write or invalid usage stays until
	// restart, because then the ledger may be missing usage.
	readFailed         bool
	unsettled          int
	tokensUsedToday    int
	tokensUsedPipeline int
	callsToday         int
	callMinutesToday   int
	costToday          float64
	costPipeline       float64
	dayStart           time.Time
	dayCostLimit       float64
	pipelineCostLimit  float64
	pipelineTokenLimit int
	// pipelineUsage holds today's settled model usage per pipeline name for
	// the pipelines' own daily caps. The store is authoritative when attached.
	pipelineUsage map[string]statestore.UsageShare
	alerts        *budgetAlerts
}

func (b *BudgetTracker) root() *BudgetTracker {
	if b.parent != nil {
		return b.parent.root()
	}
	return b
}

func (b *BudgetTracker) newRun(tokenLimit int) *BudgetTracker {
	r := b.root()
	r.mu.Lock()
	defer r.mu.Unlock()
	return &BudgetTracker{parent: r, dayCostLimit: r.dayCostLimit, pipelineCostLimit: r.pipelineCostLimit, pipelineTokenLimit: tokenLimit}
}

func (b *BudgetTracker) attachStore(store *statestore.StateStore) error {
	r := b.root()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.store = store
	r.refreshLocked(time.Now())
	return r.stateErr
}

// readFail records a failed ledger read. It never replaces a write failure.
func (r *BudgetTracker) readFail(err error) {
	if r.stateErr == nil || r.readFailed {
		r.stateErr, r.readFailed = err, true
	}
}

// readOK lifts the block a failed read set, once the ledger reads again.
func (r *BudgetTracker) readOK() {
	if r.readFailed {
		r.stateErr, r.readFailed = nil, false
	}
}

// writeFail records usage the ledger could not take, which blocks until restart.
func (r *BudgetTracker) writeFail(err error) {
	r.stateErr, r.readFailed = err, false
}

func (b *BudgetTracker) refreshLocked(now time.Time) {
	r := b.root()
	now = now.UTC()
	if statestore.UTCDay(r.dayStart) != statestore.UTCDay(now) {
		r.tokensUsedToday = 0
		r.costToday = 0
		r.callsToday = 0
		r.callMinutesToday = 0
		r.pipelineUsage = nil
		r.dayStart = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	}
	if r.store != nil {
		d, err := r.store.BudgetDay(context.Background(), now)
		if err != nil {
			r.readFail(err)
			return
		}
		r.readOK()
		r.tokensUsedToday = d.Tokens
		r.costToday = d.Cost
		r.callsToday = d.Calls
		r.callMinutesToday = d.CallMinutes
		r.unsettled = d.Unsettled
	}
}

func (b *BudgetTracker) resetIfNewDay() {
	r := b.root()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked(time.Now())
}

func (b *BudgetTracker) checkLocked(dayLimit, requested int, dayCost, pipelineCost float64) error {
	r := b.root()
	if r.stateErr != nil {
		return fmt.Errorf("BUDGET_BLOCKED: usage ledger unavailable: %w", r.stateErr)
	}
	if r.unsettled > 0 {
		return fmt.Errorf("BUDGET_BLOCKED: unresolved provider usage; reconcile pending calls before retrying")
	}
	if requested < 0 || r.tokensUsedToday < 0 || b.tokensUsedPipeline < 0 || !validCost(r.costToday) || !validCost(b.costPipeline) || !validCost(dayCost) || !validCost(pipelineCost) {
		return fmt.Errorf("BUDGET_BLOCKED: invalid usage or budget limits")
	}
	if dayLimit > 0 && requested > dayLimit-r.tokensUsedToday {
		return fmt.Errorf("BUDGET_BLOCKED: daily token limit %d would be exceeded (used: %d, requested: %d)", dayLimit, r.tokensUsedToday, requested)
	}
	if b.pipelineTokenLimit > 0 && requested > b.pipelineTokenLimit-b.tokensUsedPipeline {
		return fmt.Errorf("BUDGET_BLOCKED: per-pipeline token limit %d would be exceeded (used: %d, requested: %d)", b.pipelineTokenLimit, b.tokensUsedPipeline, requested)
	}
	if dayCost > 0 && r.costToday >= dayCost {
		return fmt.Errorf("BUDGET_BLOCKED: daily cost limit %.4f reached (spent: %.4f)", dayCost, r.costToday)
	}
	if pipelineCost > 0 && b.costPipeline >= pipelineCost {
		return fmt.Errorf("BUDGET_BLOCKED: per-pipeline cost limit %.4f reached (spent: %.4f)", pipelineCost, b.costPipeline)
	}
	return nil
}

// costReservation is what a call holds against a daily cost cap before it
// runs: its worst-case cost when reserve_max_cost is on for that cap and the
// cap is set, otherwise nothing.
func costReservation(on bool, dayCap, worstCase float64) float64 {
	if !on || dayCap <= 0 || worstCase <= 0 {
		return 0
	}
	return worstCase
}

func validCost(cost float64) bool { return cost >= 0 && !math.IsNaN(cost) && !math.IsInf(cost, 0) }

func (b *BudgetTracker) check(limit, requested int) error {
	r := b.root()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked(time.Now())
	pipelineCost := 0.0
	if b.parent != nil {
		pipelineCost = b.pipelineCostLimit
	}
	return b.checkLocked(limit, requested, r.dayCostLimit, pipelineCost)
}

func (b *BudgetTracker) CheckCost(dayLimit, pipelineLimit float64) error {
	r := b.root()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked(time.Now())
	return b.checkLocked(0, 0, dayLimit, pipelineLimit)
}

func (b *BudgetTracker) recordUsageLocked(tokens int, cost float64) {
	r := b.root()
	if tokens < 0 || !validCost(cost) || tokens > int(^uint(0)>>1)-r.tokensUsedToday || tokens > int(^uint(0)>>1)-b.tokensUsedPipeline || !validCost(r.costToday+cost) || !validCost(b.costPipeline+cost) {
		r.writeFail(fmt.Errorf("invalid provider usage"))
		return
	}
	r.tokensUsedToday += tokens
	r.costToday += cost
	b.tokensUsedPipeline += tokens
	b.costPipeline += cost
	if r.alerts != nil {
		r.alerts.observeLocked(r)
	}
}

func (b *BudgetTracker) record(tokens int) {
	r := b.root()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked(time.Now())
	b.recordUsageLocked(tokens, 0)
	if (r.stateErr == nil || r.readFailed) && r.store != nil {
		if err := r.store.AddBudgetUsage(context.Background(), time.Now(), tokens, 0, 0, 0); err != nil {
			r.writeFail(err)
		}
	}
}

func (b *BudgetTracker) RecordCost(cost float64) {
	r := b.root()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked(time.Now())
	b.recordUsageLocked(0, cost)
	if (r.stateErr == nil || r.readFailed) && r.store != nil {
		if err := r.store.AddBudgetUsage(context.Background(), time.Now(), 0, cost, 0, 0); err != nil {
			r.writeFail(err)
		}
	}
}

// Voice calls are counted and capped by the voice plugin directly on the
// store (state.AdmitVoiceCall); refreshLocked reads their totals back so
// /status shows them.

func (b *BudgetTracker) snapshot() *BudgetTracker { return b.snapshotAt(time.Now()) }

func (b *BudgetTracker) snapshotAt(now time.Time) *BudgetTracker {
	r := b.root()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked(now)
	return &BudgetTracker{tokensUsedToday: r.tokensUsedToday, tokensUsedPipeline: b.tokensUsedPipeline, costToday: r.costToday, costPipeline: b.costPipeline, callsToday: r.callsToday, callMinutesToday: r.callMinutesToday, dayStart: r.dayStart, dayCostLimit: r.dayCostLimit, pipelineCostLimit: b.pipelineCostLimit, stateErr: r.stateErr, unsettled: r.unsettled}
}

func (b *BudgetTracker) acquire(ctx context.Context) error {
	r := b.root()
	r.gateOnce.Do(func() { r.gate = make(chan struct{}, 1) })
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case r.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (b *BudgetTracker) release() { <-b.root().gate }

// admit admits one model call against the caps. A free model's call is not
// held to the cost caps, only to the token caps.
func (b *BudgetTracker) admit(ctx context.Context, cfg *config.Config, requested int, model string, free bool, worstCase float64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	r := b.root()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked(time.Now())
	r.dayCostLimit = cfg.Budgets.PerDayCost
	r.pipelineCostLimit = cfg.Budgets.PerPipelineCost
	pipelineCost := 0.0
	if b.parent != nil {
		b.pipelineCostLimit = cfg.Budgets.PerPipelineCost
		pipelineCost = b.pipelineCostLimit
	}
	dayCost := r.dayCostLimit
	if free {
		dayCost, pipelineCost = 0, 0
	}
	if err := b.checkLocked(cfg.Budgets.PerDayTokens, requested, dayCost, pipelineCost); err != nil {
		return "", err
	}
	pipeline := pipelineFromContext(ctx)
	caps := cfg.PipelineBudget(pipeline)
	if free {
		caps.PerDayCost = 0
	}
	if caps.Capped() {
		if err := b.checkPipelineDayLocked(ctx, pipeline, caps, requested, worstCase); err != nil {
			return "", err
		}
	}
	reserve := costReservation(cfg.Budgets.ReserveMaxCost, dayCost, worstCase)
	pipelineReserve := costReservation(caps.ReserveMaxCost, caps.PerDayCost, worstCase)
	if reserve > 0 {
		if r.costToday+reserve > r.dayCostLimit {
			return "", fmt.Errorf("BUDGET_BLOCKED: daily cost limit %.4f would be exceeded with this call's maximum cost %.4f (spent: %.4f)", r.dayCostLimit, reserve, r.costToday)
		}
	}
	id := newRunID(time.Now())
	if r.store != nil {
		label := statestore.UsageLabel{Model: model, Pipeline: pipeline, PipelineDayTokens: caps.PerDayTokens, PipelineDayCost: caps.PerDayCost, ReserveCost: reserve, PipelineReserveCost: pipelineReserve}
		if err := r.store.BeginBudgetCall(ctx, id, time.Now(), requested, cfg.Budgets.PerDayTokens, dayCost, label); err != nil {
			return "", err
		}
	}
	r.unsettled++
	return id, nil
}

// checkPipelineDayLocked applies one pipeline's daily caps before admission,
// so a refusal names the cap. The admission insert repeats the same checks
// atomically against the store.
func (b *BudgetTracker) checkPipelineDayLocked(ctx context.Context, pipeline string, caps config.PipelineBudgetConfig, requested int, worstCase float64) error {
	r := b.root()
	if caps.PerDayTokens < 0 || !validCost(caps.PerDayCost) {
		return fmt.Errorf("BUDGET_BLOCKED: invalid budget limits for pipeline %q", pipeline)
	}
	used := r.pipelineUsage[pipeline]
	if r.store != nil {
		u, err := r.store.PipelineBudgetDay(ctx, time.Now(), pipeline)
		if err != nil {
			r.readFail(err)
			return fmt.Errorf("BUDGET_BLOCKED: usage ledger unavailable: %w", err)
		}
		used = u
		b.setPipelineUsageLocked(u)
	}
	if caps.PerDayTokens > 0 && requested > caps.PerDayTokens-used.Tokens {
		return fmt.Errorf("BUDGET_BLOCKED: pipeline %q daily token limit %d would be exceeded (used: %d, requested: %d)", pipeline, caps.PerDayTokens, used.Tokens, requested)
	}
	if caps.PerDayCost > 0 && used.Cost >= caps.PerDayCost {
		return fmt.Errorf("BUDGET_BLOCKED: pipeline %q daily cost limit %.4f reached (spent: %.4f)", pipeline, caps.PerDayCost, used.Cost)
	}
	if reserve := costReservation(caps.ReserveMaxCost, caps.PerDayCost, worstCase); reserve > 0 && used.Cost+reserve > caps.PerDayCost {
		return fmt.Errorf("BUDGET_BLOCKED: pipeline %q daily cost limit %.4f would be exceeded with this call's maximum cost %.4f (spent: %.4f)", pipeline, caps.PerDayCost, reserve, used.Cost)
	}
	return nil
}

func (b *BudgetTracker) setPipelineUsageLocked(u statestore.UsageShare) {
	r := b.root()
	if r.pipelineUsage == nil {
		r.pipelineUsage = map[string]statestore.UsageShare{}
	}
	r.pipelineUsage[u.Name] = u
}

// recordPipelineLocked adds a settled call to its pipeline's daily total and
// reports whether the response carried that total over the pipeline's token cap.
func (b *BudgetTracker) recordPipelineLocked(pipeline string, caps config.PipelineBudgetConfig, tokens int, cost float64) error {
	r := b.root()
	if pipeline == "" {
		return nil
	}
	u := r.pipelineUsage[pipeline]
	u.Name = pipeline
	if tokens > int(^uint(0)>>1)-u.Tokens || !validCost(u.Cost+cost) {
		r.writeFail(fmt.Errorf("invalid provider usage"))
		return fmt.Errorf("BUDGET_BLOCKED: %w", r.stateErr)
	}
	u.Calls++
	u.Tokens += tokens
	u.Cost += cost
	b.setPipelineUsageLocked(u)
	if r.alerts != nil {
		r.alerts.observePipelineLocked(r, u)
	}
	if caps.PerDayTokens > 0 && u.Tokens > caps.PerDayTokens {
		return fmt.Errorf("BUDGET_BLOCKED: response exceeded pipeline %q daily token limit %d (used: %d)", pipeline, caps.PerDayTokens, u.Tokens)
	}
	return nil
}

func (b *BudgetTracker) finish(id, pipeline string, resp *CompletionResponse, callErr error, cfg *config.Config) error {
	r := b.root()
	r.mu.Lock()
	defer r.mu.Unlock()
	settleCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if resp != nil {
		tokens := resp.InputTokens + resp.OutputTokens
		if resp.InputTokens < 0 || resp.OutputTokens < 0 || tokens < 0 || !validCost(resp.CostUSD) {
			return fmt.Errorf("BUDGET_BLOCKED: invalid provider usage; reconciliation required")
		}
		if r.store != nil {
			if err := r.store.SettleBudgetCall(settleCtx, id, tokens, resp.CostUSD); err != nil {
				r.writeFail(err)
				return fmt.Errorf("BUDGET_BLOCKED: could not settle provider usage: %w", err)
			}
		}
		b.recordUsageLocked(tokens, resp.CostUSD)
		r.unsettled--
		if r.stateErr != nil {
			return fmt.Errorf("BUDGET_BLOCKED: %w", r.stateErr)
		}
		pipelineErr := b.recordPipelineLocked(pipeline, cfg.PipelineBudget(pipeline), tokens, resp.CostUSD)
		if cfg.Budgets.PerDayTokens > 0 && r.tokensUsedToday > cfg.Budgets.PerDayTokens {
			return fmt.Errorf("BUDGET_BLOCKED: response exceeded daily token limit %d (used: %d)", cfg.Budgets.PerDayTokens, r.tokensUsedToday)
		}
		if b.pipelineTokenLimit > 0 && b.tokensUsedPipeline > b.pipelineTokenLimit {
			return fmt.Errorf("BUDGET_BLOCKED: response exceeded per-pipeline token limit %d (used: %d)", b.pipelineTokenLimit, b.tokensUsedPipeline)
		}
		return pipelineErr
	}
	if !uncertainProviderError(callErr) {
		if r.store != nil {
			if err := r.store.ReleaseBudgetCall(settleCtx, id); err != nil {
				r.writeFail(err)
				return fmt.Errorf("BUDGET_BLOCKED: could not release rejected request: %w", err)
			}
		}
		r.unsettled--
	}
	return nil
}
