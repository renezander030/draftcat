package validate

import (
	"strings"
	"testing"

	"github.com/renezander030/draftcat/internal/config"
)

// A model marked free with a per-1k price is a contradiction: validate refuses it.
func TestFreeModelWithAPriceIsRefused(t *testing.T) {
	for _, m := range []config.ModelConfig{{Model: "x", Free: true, CostIn: 0.001}, {Model: "x", Free: true}} {
		rep := &validateReport{}
		checkPromptCache(&config.Config{Models: map[string]config.ModelConfig{"m": m}}, rep)
		if got, want := rep.errors(), map[bool]int{true: 1, false: 0}[m.Priced()]; got != want {
			t.Fatalf("%+v: %d errors, want %d", m, got, want)
		}
	}
}

// A free model reserves nothing by design: reserve_max_cost does not warn about it,
// while an unpriced paid model still gets the warning.
func TestReserveMaxCostSkipsFreeModels(t *testing.T) {
	cfg := &config.Config{
		Models: map[string]config.ModelConfig{"local": {Model: "l", Free: true}, "mystery": {Model: "m"}},
		Roles:  map[string]string{"triage": "local", "draft": "mystery"},
	}
	cfg.Budgets.ReserveMaxCost, cfg.Budgets.PerDayCost = true, 1
	rep := &validateReport{}
	checkReserveMaxCost(cfg, rep)
	var warned []string
	for _, f := range rep.Findings {
		warned = append(warned, f.Message)
	}
	if len(warned) != 1 || !strings.Contains(warned[0], `"draft"`) {
		t.Fatalf("only the unpriced paid model is named: %q", warned)
	}
}
