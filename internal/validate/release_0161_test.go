package validate

import (
	"fmt"
	"strings"
	"testing"

	"github.com/renezander030/draftcat/internal/config"
	skillsapi "github.com/renezander030/draftcat/internal/skills"
)

func TestApprovalWindowMinimumSecond(t *testing.T) {
	for _, window := range []string{"1ns", "500ms", "999ms", "1s", "1500ms"} {
		errs, _ := gateFindings(t, config.ToolGateConfig{Tools: []config.ToolRule{{Name: "deploy", RequireApproval: true, ApprovalWindow: window}}})
		wantError := strings.HasSuffix(window, "ms") && window != "1500ms" || window == "1ns"
		if (len(errs) > 0) != wantError {
			t.Errorf("window %s: errors %v, want error %v", window, errs, wantError)
		}
	}
}

func TestBudgetWarningCountsOutputRetryCalls(t *testing.T) {
	for _, skill := range []bool{false, true} {
		for _, retries := range []int{-1, 0, 2, 3} {
			st := config.StepConfig{Name: "classify", Type: "ai", Prompt: "classify", OutputSchema: map[string]interface{}{"label": map[string]interface{}{"type": "string"}}}
			if retries >= 0 {
				st.OutputRetries = &retries
			}
			skills := map[string]*skillsapi.SkillDef{}
			if skill {
				st.Skill = "classifier"
				skills[st.Skill] = &skillsapi.SkillDef{OutputSchema: st.OutputSchema}
				st.OutputSchema = nil
			}
			cfg := &config.Config{Pipelines: []config.PipelineConfig{{Name: "p", Steps: []config.StepConfig{st}}}}
			cfg.Budgets.PerStepTokens, cfg.Budgets.PerPipelineTokens = 100, 150
			rep := &validateReport{}
			checkPipelines(cfg, skills, "skills", rep)
			found := false
			for _, f := range rep.Findings {
				if f.Level == "warn" && strings.Contains(f.Message, "per_step_tokens") {
					found = true
					calls := 1 + retries
					if retries < 0 {
						calls = 2
					}
					if !strings.Contains(f.Message, fmt.Sprintf("%d ai call(s)", calls)) {
						t.Errorf("wrong maximum call count: %s", f.Message)
					}
				}
			}
			if found != (retries != 0) {
				t.Errorf("skill %v retries %d: warnings %+v", skill, retries, rep.Findings)
			}
		}
	}
	// An ai step with no output schema cannot retry its output.
	cfg := &config.Config{Pipelines: []config.PipelineConfig{{Name: "plain", Steps: []config.StepConfig{{Name: "plain", Type: "ai", Prompt: "hello"}}}}}
	cfg.Budgets.PerStepTokens, cfg.Budgets.PerPipelineTokens = 100, 150
	for _, f := range runCheckPipelines(cfg).Findings {
		if strings.Contains(f.Message, "per_step_tokens") {
			t.Fatalf("plain call counted twice: %+v", f)
		}
	}
}
