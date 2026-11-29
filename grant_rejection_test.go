package main

import (
	"strings"
	"testing"
	"time"
)

// An operator's exact rejection outranks a standing grant: a call the
// operator skipped is not released by a grant issued afterwards while the
// rejection is still inside repeat_window. A different call still is.
func TestStandingGrantDoesNotReleaseARejectedCall(t *testing.T) {
	useReliabilityStore(t)
	ch := &recordingApprovalChannel{action: "skip"}
	cfg := grantsBy(gateCfg(grantableEmail()), 4242)
	g := newToolGate(cfg, ch)
	if _, r := postGate(t, g, `{"action_id":"x-1","tool":"send_email","args":{"to":"a@example.com"}}`); r.Decision != "deny" || r.DecidedBy != "operator" {
		t.Fatalf("the operator rejects the first call: %+v", r)
	}
	if msg := grantCommand("/grant", "send_email 1h 5", 4242, cfg.ToolGate, time.Now()); !strings.HasPrefix(msg, "Granted g_") {
		t.Fatalf("grant: %s", msg)
	}
	_, r := postGate(t, g, `{"action_id":"x-2","tool":"send_email","args":{"to":"a@example.com"}}`)
	if r.Decision != "deny" || r.DecidedBy != "repeat-guard" {
		t.Fatalf("the rejected call stays rejected under a later grant: %+v", r)
	}
	_, r = postGate(t, g, `{"action_id":"x-3","tool":"send_email","args":{"to":"b@example.com"}}`)
	if r.Decision != "allow" || r.DecidedBy != "grant" {
		t.Fatalf("a different call is still released by the grant: %+v", r)
	}
}
