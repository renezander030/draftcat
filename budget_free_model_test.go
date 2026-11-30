package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/renezander030/draftcat/internal/config"
)

// Once the day's cost cap is spent, a model marked free still runs: the cap
// holds paid calls, not free ones. A paid model is still refused.
func TestFreeModelRunsPastTheCostCap(t *testing.T) {
	st := useReliabilityStore(t)
	s := &llmServer{steps: []func(http.ResponseWriter){completionWith(`ok`)}}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	defer srv.Close()
	cfg := llmCfg(srv.URL, "openai")
	cfg.Budgets.PerDayCost = 0.01
	cfg.Models["local"] = config.ModelConfig{Model: "local/llama", MaxTokens: 64, Free: true}
	cfg.Roles["triage"] = "local"
	b := &BudgetTracker{dayStart: time.Now()}
	if err := b.attachStore(st); err != nil {
		t.Fatal(err)
	}
	if err := st.AddBudgetUsage(context.Background(), time.Now(), 0, 0.02, 0, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := callLLM(context.Background(), cfg, "drafter", "hi", b); err == nil || !strings.Contains(err.Error(), "daily cost limit") {
		t.Fatalf("a paid call past the cap is refused: %v", err)
	}
	if _, err := callLLM(context.Background(), cfg, "triage", "hi", b); err != nil {
		t.Fatalf("a free model's call runs past the cost cap: %v", err)
	}
	cfg.Budgets.PerDayTokens = 1
	if _, err := callLLM(context.Background(), cfg, "triage", "hi", b); err == nil || !strings.Contains(err.Error(), "token") {
		t.Fatalf("token caps still hold a free model: %v", err)
	}
}
