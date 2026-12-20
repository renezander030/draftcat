package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/renezander030/draftcat/internal/config"
)

// waitingChannel answers no prompt: it returns when the wait's context ends,
// either as a timeout decision or, like the Telegram channel, as an error.
// While waiting it records the open gate's expiry from the state store.
type waitingChannel struct {
	stubApprovalChannel
	asError bool
	expires time.Time
	opened  time.Time
}

func (c *waitingChannel) SendForApproval(ctx context.Context, _ string, _ []int64) (OperatorDecision, error) {
	if open, err := state.OpenApprovals(); err == nil && len(open) == 1 {
		c.opened, c.expires = open[0].OpenedAt, open[0].ExpiresAt
	}
	<-ctx.Done()
	if c.asError {
		return OperatorDecision{Action: "timeout"}, errors.New("approval timeout")
	}
	return OperatorDecision{Action: "timeout"}, nil
}

func approvalDeadlinePipeline() config.PipelineConfig {
	return config.PipelineConfig{Name: "pipeline", Steps: []config.StepConfig{
		{Name: "example-step", Type: "approval"},
		{Name: "notify", Type: "deterministic", Action: "notify"},
	}}
}

// A run whose pipeline_total is shorter than the approval window ends the wait
// at the run's deadline: the error names that deadline, not an expired
// approval, and the open gate shows the run's deadline as its expiry.
func TestRunDeadlineEndingApprovalIsNamed(t *testing.T) {
	for _, asError := range []bool{false, true} {
		useReliabilityStore(t)
		cfg := &config.Config{Timeouts: config.TimeoutConfig{OperatorApproval: "1h", PipelineTotal: "150ms"}}
		ch := &waitingChannel{asError: asError}
		err := runPipeline(cfg, approvalDeadlinePipeline(), &BudgetTracker{dayStart: time.Now()}, ch, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "timeouts.pipeline_total (150ms)") || !strings.Contains(err.Error(), "1h0m0s approval window") {
			t.Fatalf("asError=%v: the run deadline is named: %v", asError, err)
		}
		// The store keeps whole seconds: the run deadline is at most a second
		// out, the approval window an hour.
		if ch.expires.IsZero() || ch.expires.Sub(ch.opened) > time.Second {
			t.Fatalf("asError=%v: the open gate expires at the run deadline, opened %v expires %v", asError, ch.opened, ch.expires)
		}
	}
}

// When the approval window is the shorter one, the error stays the approval's
// own timeout and the open gate keeps the window, not the run's hour.
func TestApprovalWindowEndingFirstKeepsItsError(t *testing.T) {
	useReliabilityStore(t)
	cfg := &config.Config{Timeouts: config.TimeoutConfig{OperatorApproval: "100ms", PipelineTotal: "1h"}}
	ch := &waitingChannel{}
	err := runPipeline(cfg, approvalDeadlinePipeline(), &BudgetTracker{dayStart: time.Now()}, ch, nil, nil)
	if err == nil || strings.Contains(err.Error(), "pipeline_total") || !strings.Contains(err.Error(), "approval not completed (timeout)") {
		t.Fatalf("the approval window's timeout is reported: %v", err)
	}
	if ch.expires.IsZero() || ch.expires.Sub(ch.opened) > time.Second {
		t.Fatalf("the open gate expires with the approval window, opened %v expires %v", ch.opened, ch.expires)
	}
}
