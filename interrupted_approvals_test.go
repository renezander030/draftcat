package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	statestore "github.com/renezander030/draftcat/internal/state"
)

// At start, a gate left open by the last shutdown is closed out and reported;
// when those gates cannot be read, the operator is told that instead of
// hearing nothing, as if none had been open.
func TestStartupReportsInterruptedApprovals(t *testing.T) {
	for _, unreadable := range []bool{false, true} {
		st, err := statestore.OpenStateStore(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		now := time.Now()
		if _, err := st.BeginApproval("example-pipeline", "example-step", "h", 1, now, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if unreadable {
			if _, err := st.DB().ExecContext(t.Context(), "DROP TABLE pending_approvals"); err != nil {
				t.Fatal(err)
			}
		}
		ch := newRecordingChannel()
		reconcileInterruptedApprovals(st, ch)
		select {
		case msg := <-ch.mu:
			want := "example-pipeline / example-step"
			if unreadable {
				want = "could not be read"
			}
			if !strings.Contains(msg, want) {
				t.Errorf("unreadable=%v: notice %q lacks %q", unreadable, msg, want)
			}
		default:
			t.Errorf("unreadable=%v: the operator is not told", unreadable)
		}
	}
}
