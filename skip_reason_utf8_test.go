package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/renezander030/draftcat/internal/config"
	"github.com/renezander030/draftcat/internal/relay"
	statestore "github.com/renezander030/draftcat/internal/state"
)

func TestSignedSkipReasonTruncationPreservesUTF8(t *testing.T) {
	for _, last := range []string{"ä", "€", "🙂"} {
		t.Run(last, func(t *testing.T) {
			st := useReliabilityStore(t)
			t.Setenv("DRAFTCAT_APPROVAL_SECRET", "test-note-secret")
			prefix := strings.Repeat("a", relay.MaxReasonLen-1)
			if err := recordSkip([]byte("test-note-secret"), "unicode-run", "example-pipeline", config.StepConfig{Name: "example-step", Type: "approval"}, "example-draft", time.Hour, 1, 7, prefix+last); err != nil {
				t.Fatal(err)
			}
			recs, err := st.ApprovalsForRun("unicode-run")
			if err != nil || len(recs) != 1 {
				t.Fatalf("receipts: %v %v", recs, err)
			}
			notes, err := st.ApprovalNotes([]string{recs[0].ReceiptID})
			if err != nil {
				t.Fatal(err)
			}
			note := notes[recs[0].ReceiptID]
			if !utf8.ValidString(note.Reason) || note.Reason != prefix {
				t.Fatalf("truncated reason must end on a character boundary: bytes=%d valid=%v", len(note.Reason), utf8.ValidString(note.Reason))
			}
			encoded, err := json.Marshal(note)
			if err != nil {
				t.Fatal(err)
			}
			var decoded statestore.ApprovalNote
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatal(err)
			}
			if got := noteView(decoded, []byte("test-note-secret")).Verification; got != "ok" {
				t.Fatalf("exported note signature: %s", got)
			}
		})
	}
}
