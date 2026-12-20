package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// allowingChannel approves with "Approve + allow" when the prompt offers it.
type allowingChannel struct {
	recordingApprovalChannel
	offered []time.Duration
}

func (c *allowingChannel) SendForApproval(ctx context.Context, d string, a []int64) (OperatorDecision, error) {
	c.mu.Lock()
	c.drafts = append(c.drafts, d)
	c.offered = append(c.offered, allowOffer(ctx))
	c.mu.Unlock()
	return OperatorDecision{Action: "approve", ApproverID: 4242, AllowFor: allowOffer(ctx)}, nil
}

// "Approve + allow 1h" approves the call and allows the same call (agent, tool
// and arguments) for the next hour; other arguments still reach a human.
func TestApproveAndAllowTheSameCall(t *testing.T) {
	st := useReliabilityStore(t)
	ch := &allowingChannel{}
	cfg := grantsBy(gateCfg(grantableEmail()), 4242)
	g := newToolGate(cfg, ch)
	_, r := postGate(t, g, `{"action_id":"a-1","agent":"inbox","tool":"send_email","args":{"to":"a@example.com"}}`)
	if r.Decision != "allow" || r.DecidedBy != "operator" || !strings.Contains(r.Reason, "the same call is allowed for 1h") {
		t.Fatalf("the operator approves and allows the same call: %+v", r)
	}
	if len(ch.offered) != 1 || ch.offered[0] != time.Hour {
		t.Fatalf("the prompt offers an hour: %v", ch.offered)
	}
	if _, r := postGate(t, g, `{"action_id":"a-2","agent":"inbox","tool":"send_email","args":{"to":"a@example.com"}}`); r.DecidedBy != "grant" {
		t.Fatalf("the same call is released without a prompt: %+v", r)
	}
	if _, r := postGate(t, g, `{"action_id":"a-3","agent":"inbox","tool":"send_email","args":{"to":"b@example.com"}}`); r.DecidedBy != "operator" {
		t.Fatalf("other arguments reach a human: %+v", r)
	}
	if _, r := postGate(t, g, `{"action_id":"a-4","agent":"other","tool":"send_email","args":{"to":"a@example.com"}}`); r.DecidedBy != "operator" {
		t.Fatalf("another agent reaches a human: %+v", r)
	}
	grants, err := st.ToolGrants(time.Now(), false)
	used := 0
	for _, gr := range grants {
		if gr.ArgsHash == "" || gr.GrantedBy != 4242 || gr.ExpiresAt.Sub(gr.GrantedAt) != time.Hour {
			t.Fatalf("an exact-call grant for an hour by the operator: %+v", gr)
		}
		used += gr.Uses
	}
	if err != nil || len(grants) != 3 || used != 1 {
		t.Fatalf("each of the three taps stored one grant, one use taken: %+v %v", grants, err)
	}
}

// A tool without allow_grants is never offered the button.
func TestApproveAndAllowIsOfferedOnlyWhereGrantsAre(t *testing.T) {
	useReliabilityStore(t)
	ch := &allowingChannel{}
	rule := grantableEmail()
	rule.AllowGrants = false
	g := newToolGate(grantsBy(gateCfg(rule), 4242), ch)
	postGate(t, g, `{"action_id":"b-1","tool":"send_email","args":{"to":"a@example.com"}}`)
	if _, r := postGate(t, g, `{"action_id":"b-2","tool":"send_email","args":{"to":"a@example.com"}}`); r.DecidedBy != "operator" || ch.offered[0] != 0 {
		t.Fatalf("no offer, no grant: %+v %v", r, ch.offered)
	}
}

// Telegram shows the button only when offered, and a tap returns the offer.
func TestTelegramApproveAndAllowButton(t *testing.T) {
	t.Parallel() // waits on timers; touches no package state or env
	bot, s := newScriptedBot()
	bot.startPump(2 * time.Millisecond)
	defer bot.stopPump()
	res := make(chan OperatorDecision, 1)
	go func() {
		d, _ := bot.SendForApproval(withAllowOffer(context.Background(), time.Hour), "draft", nil)
		res <- d
	}()
	waitFor(t, "prompt", func() bool { return s.sentCount() == 1 })
	s.push(cbUpdate(1, 1, 7, approveAllowData))
	select {
	case d := <-res:
		if d.Action != "approve" || d.ApproverID != 7 || d.AllowFor != time.Hour {
			t.Fatalf("decision = %+v", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no decision")
	}
	// Without the offer the same callback is not an approval.
	res2 := make(chan OperatorDecision, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	go func() { d, _ := bot.SendForApproval(ctx, "draft", nil); res2 <- d }()
	waitFor(t, "second prompt", func() bool { return s.sentCount() == 2 })
	s.push(cbUpdate(2, 2, 7, approveAllowData))
	if d := <-res2; d.Action == "approve" {
		t.Fatalf("an unoffered tap must not approve: %+v", d)
	}
}

// A call that names no agent is allowed again only without an agent name: the
// exact-call grant does not become a grant for every agent.
func TestApproveAndAllowWithoutAgentStaysExact(t *testing.T) {
	useReliabilityStore(t)
	ch := &allowingChannel{}
	g := newToolGate(grantsBy(gateCfg(grantableEmail()), 4242), ch)
	if _, r := postGate(t, g, `{"action_id":"u-1","tool":"send_email","args":{"to":"a@example.com"}}`); r.DecidedBy != "operator" {
		t.Fatalf("the operator approves and allows: %+v", r)
	}
	if _, r := postGate(t, g, `{"action_id":"u-2","tool":"send_email","args":{"to":"a@example.com"}}`); r.DecidedBy != "grant" {
		t.Fatalf("the same unnamed call is released: %+v", r)
	}
	if _, r := postGate(t, g, `{"action_id":"u-3","agent":"other","tool":"send_email","args":{"to":"a@example.com"}}`); r.DecidedBy != "operator" {
		t.Fatalf("a named agent with the same arguments reaches a human: %+v", r)
	}
}
