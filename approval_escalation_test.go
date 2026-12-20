package main

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renezander030/draftcat/internal/config"
)

// slowApprover decides after its stub delay and keeps every channel message.
type slowApprover struct {
	stubApprovalChannel
	mu   sync.Mutex
	sent []string
}

func (s *slowApprover) Send(text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, text)
	return nil
}

func (s *slowApprover) reminders() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, m := range s.sent {
		if strings.Contains(m, "Still waiting on approval") {
			out = append(out, m)
		}
	}
	return out
}

// escalate_after on an approval step re-notifies the operator channel while
// the gate is still undecided, naming escalate_to; a gate decided before then
// sends no reminder.
func TestApprovalStepEscalatesWhileUndecided(t *testing.T) {
	for _, c := range []struct {
		name      string
		delay     time.Duration
		reminders int
	}{
		{"undecided past escalate_after", 250 * time.Millisecond, 1},
		{"decided before escalate_after", 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			useReliabilityStore(t)
			cfg := &config.Config{Timeouts: config.TimeoutConfig{OperatorApproval: "1h"}}
			ch := &slowApprover{stubApprovalChannel: stubApprovalChannel{action: "approve", id: 7, delay: c.delay}}
			p := config.PipelineConfig{Name: "example-pipeline", Steps: []config.StepConfig{
				{Name: "example-step", Type: "approval", EscalateAfter: "50ms", EscalateTo: []int64{99}},
			}}
			if err := runPipeline(cfg, p, &BudgetTracker{dayStart: time.Now()}, ch, nil, nil); err != nil {
				t.Fatal(err)
			}
			got := ch.reminders()
			if len(got) != c.reminders {
				t.Fatalf("want %d reminder(s), got %q", c.reminders, got)
			}
			if c.reminders == 1 && (!strings.Contains(got[0], "example-pipeline / example-step") || !strings.Contains(got[0], "99")) {
				t.Fatalf("the reminder names the gate and escalate_to: %q", got[0])
			}
		})
	}
}
