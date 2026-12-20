package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/renezander030/draftcat/internal/config"
	"github.com/renezander030/draftcat/internal/obs"
)

func TestOutputPolicyRefusalStepSpanKeepsUsage(t *testing.T) {
	useReliabilityStore(t)
	var buf lockedBuffer
	obs.Enable(&buf)
	t.Cleanup(func() { obs.Enable(io.Discard) })
	s := &llmServer{steps: []func(http.ResponseWriter){completionWith(`{"score":4}`)}}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	defer srv.Close()
	cfg, p := scorePipeline(srv.URL)
	cfg.ModelPolicy.Rules = []config.ModelPolicyRule{{ID: "blocked", Phase: "output", Pattern: "score", Action: "deny"}}
	if err := runPipeline(cfg, p, &BudgetTracker{dayStart: time.Now()}, nil, nil, nil); err == nil {
		t.Fatal("output policy must stop the pipeline")
	}
	if s.hitCount() != 1 {
		t.Fatalf("policy denials must not retry: %d calls", s.hitCount())
	}
	for _, line := range strings.Split(buf.String(), "\n") {
		var rec map[string]interface{}
		if json.Unmarshal([]byte(line), &rec) == nil && rec["span"] == "step" && rec["name"] == "classify" {
			if rec["status"] != "error" || rec["tokens"] != float64(15) || rec["model"] != "x" || rec["cost_usd"] == nil {
				t.Fatalf("policy-refused reply lost paid usage: %v", rec)
			}
			return
		}
	}
	t.Fatal("missing failed step span")
}
