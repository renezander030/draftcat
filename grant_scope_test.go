package main

import (
	"strings"
	"testing"
	"time"
)

// A grant scoped to argument values releases only the calls whose arguments
// match; any other call of the tool still goes to a human, uncounted.
func TestStandingGrantScopedToArguments(t *testing.T) {
	st := useReliabilityStore(t)
	ch := &recordingApprovalChannel{action: "skip"}
	cfg := grantsBy(gateCfg(grantableEmail()), 4242)
	msg := grantCommand("/grant", "send_email 1h 5 to=*@example.com", 4242, cfg.ToolGate, time.Now())
	if !strings.HasPrefix(msg, "Granted g_") || !strings.Contains(msg, "only to=*@example.com") {
		t.Fatalf("grant: %s", msg)
	}
	g := newToolGate(cfg, ch)
	if _, r := postGate(t, g, `{"action_id":"s-1","tool":"send_email","args":{"to":"anna@example.com"}}`); r.DecidedBy != "grant" {
		t.Fatalf("a matching call is released by the grant: %+v", r)
	}
	if _, r := postGate(t, g, `{"action_id":"s-2","tool":"send_email","args":{"to":"anna@example.org"}}`); r.DecidedBy != "operator" {
		t.Fatalf("a call outside the scope goes to a human: %+v", r)
	}
	if _, r := postGate(t, g, `{"action_id":"s-3","tool":"send_email","args":{"cc":"anna@example.com"}}`); r.DecidedBy != "operator" {
		t.Fatalf("a call without the scoped argument goes to a human: %+v", r)
	}
	grants, err := st.ToolGrants(time.Now(), false)
	if err != nil || len(grants) != 1 || grants[0].Uses != 1 || grants[0].Scope["to"] != "*@example.com" {
		t.Fatalf("one use taken, scope stored: %+v %v", grants, err)
	}
	if list := grantCommand("/grants", "", 4242, cfg.ToolGate, time.Now(), 4242); !strings.Contains(list, "only to=*@example.com") {
		t.Fatalf("/grants shows the scope: %s", list)
	}
}

func TestGrantScopeRefusals(t *testing.T) {
	useReliabilityStore(t)
	cfg := grantsBy(gateCfg(grantableEmail()), 4242)
	for _, args := range []string{"send_email 1h to=", "send_email 1h =x", "send_email 1h to=[", "send_email 1h to=a to=b"} {
		if msg := grantCommand("/grant", args, 4242, cfg.ToolGate, time.Now()); !strings.HasPrefix(msg, "Grant refused") {
			t.Fatalf("%q: %s", args, msg)
		}
	}
}
