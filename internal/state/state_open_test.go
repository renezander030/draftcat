package state

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// Every in-memory store starts from the same schema copy and is its own
// database: a write to one is not seen by another, and each has the schema a
// file store gets, migrated columns included.
func TestOpenStateStore_MemoryStoresAreSeparate(t *testing.T) {
	a, err := OpenStateStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := OpenStateStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if won, err := a.TryMarkSeen("p", "s", "item", time.Now()); err != nil || !won {
		t.Fatalf("mark in a: won=%v err=%v", won, err)
	}
	if won, err := b.TryMarkSeen("p", "s", "item", time.Now()); err != nil || !won {
		t.Fatalf("b saw a's item: won=%v err=%v", won, err)
	}
	file, err := OpenStateStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	schema := func(s *StateStore) map[string]bool {
		t.Helper()
		tx, err := s.db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		cols, err := tableColumns(tx)
		if err != nil {
			t.Fatal(err)
		}
		return cols
	}
	mem, disk := schema(b), schema(file)
	if len(mem) != len(disk) || !mem["budget_calls.reserved_pipeline_cost"] {
		t.Fatalf("memory store has %d columns, file store %d", len(mem), len(disk))
	}
	for c := range disk {
		if !mem[c] {
			t.Errorf("memory store lacks %s", c)
		}
	}
}

// OpenApprovals is the live read of the same rows the reconciler consumes:
// pending until resolved, gone once a terminal decision closed the gate.
func TestOpenApprovals_ListsPendingUntilResolved(t *testing.T) {
	s := newTempStore(t)
	now := time.Now()
	a, _ := s.BeginApproval("invoices", "release", "h1", 1, now.Add(-time.Minute), now.Add(time.Hour))
	b, _ := s.BeginApproval("tool-gate", "send_email", "sha256:h2", 1, now, now.Add(time.Hour))

	open, err := s.OpenApprovals()
	if err != nil || len(open) != 2 {
		t.Fatalf("open = %d rows (err %v), want 2", len(open), err)
	}
	if open[0].ID != a || open[1].ID != b {
		t.Fatalf("open gates not oldest first: %+v", open)
	}

	if err := s.ResolveApproval(a); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	open, _ = s.OpenApprovals()
	if len(open) != 1 || open[0].Pipeline != "tool-gate" || open[0].Step != "send_email" {
		t.Fatalf("after resolving one, open = %+v, want only the tool-gate row", open)
	}
}

func TestOpenApprovals_NilStoreIsEmpty(t *testing.T) {
	var s *StateStore
	if rows, err := s.OpenApprovals(); err != nil || len(rows) != 0 {
		t.Fatalf("nil store returned %v, %v", rows, err)
	}
}
