package main

import (
	"context"
	"strings"
	"testing"
)

// A ledger that cannot be read for a moment blocks model calls only while it
// cannot be read: once it reads again, calls are admitted without a restart.
func TestBudgetRecoversWhenTheLedgerReadsAgain(t *testing.T) {
	st := newTempStateStore(t)
	b := &BudgetTracker{}
	if err := b.attachStore(st); err != nil {
		t.Fatal(err)
	}
	db := st.DB()
	if _, err := db.ExecContext(context.Background(), `ALTER TABLE budget_days RENAME TO budget_days_away`); err != nil {
		t.Fatal(err)
	}
	if err := b.check(1000, 10); err == nil || !strings.Contains(err.Error(), "usage ledger unavailable") {
		t.Fatalf("an unreadable ledger blocks the call: %v", err)
	}
	if _, err := db.ExecContext(context.Background(), `ALTER TABLE budget_days_away RENAME TO budget_days`); err != nil {
		t.Fatal(err)
	}
	if err := b.check(1000, 10); err != nil {
		t.Fatalf("the call is admitted once the ledger reads again: %v", err)
	}
}

// Usage the ledger could not take keeps the block: the day's total may be
// missing it, so only a restart after reconciliation lifts it.
func TestBudgetWriteFailureStaysBlocked(t *testing.T) {
	st := newTempStateStore(t)
	b := &BudgetTracker{}
	if err := b.attachStore(st); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.recordUsageLocked(-1, 0)
	b.mu.Unlock()
	if err := b.check(1000, 10); err == nil {
		t.Fatal("invalid usage blocks the next call")
	}
	if err := b.check(1000, 10); err == nil {
		t.Fatal("and keeps blocking after a good read")
	}
}
