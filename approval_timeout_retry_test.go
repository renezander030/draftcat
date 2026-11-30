package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/renezander030/draftcat/internal/config"
)

// silentThenApprove leaves the first prompt unanswered and approves the next.
type silentThenApprove struct {
	stubApprovalChannel
	mu    sync.Mutex
	asked int
}

func (c *silentThenApprove) SendForApproval(ctx context.Context, _ string, _ []int64) (OperatorDecision, error) {
	c.mu.Lock()
	c.asked++
	n := c.asked
	c.mu.Unlock()
	if n == 1 {
		<-ctx.Done()
		return OperatorDecision{Action: "timeout"}, nil
	}
	return OperatorDecision{Action: "approve", ApproverID: 7}, nil
}

// Silence is not a refusal: the retry of a call whose approval timed out goes
// to the operator again instead of being denied as a repeat of a rejection.
func TestTimedOutApprovalIsAskedAgainOnRetry(t *testing.T) {
	useReliabilityStore(t)
	cfg := gateCfg(config.ToolRule{Name: "send_email", RequireApproval: true})
	cfg.Timeouts.OperatorApproval = "1s"
	ch := &silentThenApprove{}
	g := newToolGate(cfg, ch)
	if _, r := postGate(t, g, `{"action_id":"t-1","tool":"send_email","args":{"to":"a@example.com"}}`); r.Decision != "deny" {
		t.Fatalf("the unanswered call is denied: %+v", r)
	}
	time.Sleep(20 * time.Millisecond)
	_, r := postGate(t, g, `{"action_id":"t-2","tool":"send_email","args":{"to":"a@example.com"}}`)
	if r.Decision != "allow" || r.DecidedBy != "operator" {
		t.Fatalf("the retry reaches the operator, who approves it: %+v", r)
	}
	if ch.asked != 2 {
		t.Fatalf("the operator is asked twice, got %d", ch.asked)
	}
}
