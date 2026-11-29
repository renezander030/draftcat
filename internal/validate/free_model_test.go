package validate

import (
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
