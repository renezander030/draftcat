package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/renezander030/draftcat/internal/config"
	"github.com/renezander030/draftcat/internal/relay"
)

func TestReserveCachePremiumOnlyForMarkedCalls(t *testing.T) {
	for _, prefix := range []string{"", "other", "rules", "rules data", " "} {
		t.Run(prefix, func(t *testing.T) {
			var content json.RawMessage
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Messages []struct {
						Content json.RawMessage `json:"content"`
					} `json:"messages"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				content = req.Messages[0].Content
				_, _ = io.WriteString(w, smallPaidCompletion)
			}))
			defer srv.Close()
			cfg := providerBudgetConfig(srv.URL)
			cfg.Provider.Type = "openrouter"
			cfg.Models["m"] = config.ModelConfig{Model: "anthropic/claude-haiku-5.5", PromptCache: true, MaxTokens: 1, CostIn: 100, CostOut: 1}
			cfg.Budgets.ReserveMaxCost, cfg.Budgets.PerDayCost = true, 0.45
			b := &BudgetTracker{dayStart: time.Now()}
			if err := b.attachStore(providerBudgetStore(t)); err != nil {
				t.Fatal(err)
			}
			// 10 prompt bytes => 4 input tokens, 0.401 without the cache premium.
			_, err := callLLM(withStablePrefix(context.Background(), prefix), cfg, "drafter", "rules data", b.newRun(0))
			marked := prefix == "rules" || prefix == "rules data"
			if marked {
				if err == nil || !strings.Contains(err.Error(), "BUDGET_BLOCKED") {
					t.Fatalf("marked call must reserve premium: %v", err)
				}
			} else if err != nil || !strings.HasPrefix(string(content), `"`) {
				t.Fatalf("plain call should fit, content %s: %v", content, err)
			}
		})
	}
}

func TestRemovedOperatorGrantIsListedAsEnded(t *testing.T) {
	useReliabilityStore(t)
	now := time.Now()
	cfg := grantsBy(gateCfg(grantableEmail()), 9, 222)
	grantCommand("/grant", "send_email 2h 10", 222, cfg.ToolGate, now)
	grantCommand("/grant", "send_email 2h 10", 9, cfg.ToolGate, now)
	// Drive the command entry point, so it must pass current allowed_users.
	cfg.Telegram.Security.AllowedUsers = []int64{9}
	rec := &tgRecorder{answers: map[string]string{}}
	bot, _ := newScriptedBot()
	bot.api = rec.api
	handleCommand("/grants", "", 9, bot, newScheduler(nil), nil, cfg, nil)
	text := strings.Join(rec.sent, "\n")
	if !strings.Contains(text, "Ended grants:") || !strings.Contains(text, "operator 222 removed") || !strings.Contains(text, "Live grants:") {
		t.Fatalf("removed operator still shown as live: %s", text)
	}
}

func TestRelayLateDecisionAfterTimeoutGetsGone(t *testing.T) {
	f := newFakeRelay(t)
	rc, callback := newTestRelayChannel(t, f, twoOps)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); _, _ = rc.SendForApproval(ctx, "draft", nil) }()
	req := f.dispatch(t)
	<-done // The pending gate has been removed before the late callback.
	d := relay.Decision{Protocol: relay.Version, ApprovalID: req.ApprovalID, Nonce: req.Callback.Nonce, Decision: relay.ActionApprove, PayloadHash: req.PayloadHash, Approver: relay.Approver{ID: twoOps[0].Identity, Channel: "teams"}}
	resp := postDecision(t, callback, d, testRelaySecret, time.Now())
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("late callback = %d, want 410", resp.StatusCode)
	}
	// Expired history keeps the nonce/hash checks, not just the approval ID.
	forged := d
	forged.Nonce = "wrong"
	bad := postDecision(t, callback, forged, testRelaySecret, time.Now())
	_ = bad.Body.Close()
	if bad.StatusCode != http.StatusForbidden {
		t.Fatalf("forged late callback = %d, want 403", bad.StatusCode)
	}
	// Unknown identifiers retain the non-disclosing 409 response.
	d.ApprovalID = "unknown"
	resp2 := postDecision(t, callback, d, testRelaySecret, time.Now())
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("unknown = %d, want 409", resp2.StatusCode)
	}
}

func TestRelayExpiryHistoryIsBounded(t *testing.T) {
	now := time.Now()
	r := &RelayChannel{pending: map[string]*relayGate{}, expired: map[string]*relayGate{"old": {pending: relay.Pending{ExpiresAt: now.Add(-11 * time.Minute)}}}}
	for i := range 1025 {
		deadline := now.Add(time.Duration(i)*time.Millisecond - time.Second)
		r.pending[fmt.Sprint(i)] = &relayGate{pending: relay.Pending{ExpiresAt: deadline}}
		r.retireGate(fmt.Sprint(i), deadline, now.Add(time.Duration(i)*time.Millisecond))
	}
	if len(r.expired) != 1024 || r.expired["old"] != nil || r.expired["0"] != nil {
		t.Fatalf("expiry history failed to prune oldest: count=%d", len(r.expired))
	}
	r.retireGate("canceled", now.Add(time.Hour), now.Add(11*time.Minute))
	if len(r.expired) != 0 {
		t.Fatalf("expired history retained: %d", len(r.expired))
	}
}

func TestCronLongNameStillSendsKeyboard(t *testing.T) {
	for _, name := range []string{strings.Repeat("n", 52), strings.Repeat("n", 53), strings.Repeat("ä", 27)} {
		for _, paused := range []bool{false, true} {
			cfg := &config.Config{Pipelines: []config.PipelineConfig{{Name: name, Schedule: "1h"}, {Name: "short", Schedule: "manual"}}}
			sched := newScheduler(cfg.Pipelines)
			if paused {
				sched.Pause(name)
			}
			bot, _ := newScriptedBot()
			sent := false
			bot.api = func(method string, payload map[string]interface{}) (json.RawMessage, error) {
				if method != "sendMessage" {
					return json.RawMessage(`true`), nil
				}
				sent = true
				body, _ := json.Marshal(payload)
				var msg struct {
					Text   string `json:"text"`
					Markup struct {
						Rows [][]struct {
							Data string `json:"callback_data"`
						} `json:"inline_keyboard"`
					} `json:"reply_markup"`
				}
				_ = json.Unmarshal(body, &msg)
				for _, row := range msg.Markup.Rows {
					for _, b := range row {
						if len(b.Data) > 64 {
							t.Errorf("oversize callback: %d bytes", len(b.Data))
						}
					}
				}
				if len(name) > 52 && !strings.Contains(msg.Text, "52 bytes") {
					t.Errorf("missing long-name explanation: %s", msg.Text)
				}
				return json.RawMessage(`{"message_id":1}`), nil
			}
			handleCron("", bot, sched)
			if !sent {
				t.Fatal("/cron sent nothing")
			}
		}
	}
}
