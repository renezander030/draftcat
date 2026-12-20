package validate

import (
	"testing"

	"github.com/renezander030/draftcat/internal/config"
)

func schedulePipeline(p config.PipelineConfig) *config.Config {
	p.Name = "p"
	p.Steps = []config.StepConfig{{Name: "fetch", Type: "deterministic"}}
	return &config.Config{Pipelines: []config.PipelineConfig{p}}
}

func TestValidateAcceptsCalendarSchedules(t *testing.T) {
	for _, spec := range []string{"30m", "0 8 * * 1-5", "@daily", "*/15 9-17 * * mon-fri"} {
		rep := runCheckPipelines(schedulePipeline(config.PipelineConfig{Schedule: spec, Timezone: "Europe/Berlin"}))
		if errs := findingsAt(rep, "error", ".schedule"); len(errs) != 0 {
			t.Errorf("%q rejected: %+v", spec, errs)
		}
	}
}

func TestValidateRejectsBadScheduleAndZone(t *testing.T) {
	if errs := findingsAt(runCheckPipelines(schedulePipeline(config.PipelineConfig{Schedule: "0 25 * * *"})), "error", ".schedule"); len(errs) == 0 {
		t.Error("hour 25 accepted")
	}
	if errs := findingsAt(runCheckPipelines(schedulePipeline(config.PipelineConfig{Schedule: "0 8 * * *", Timezone: "Europe/Atlantis"})), "error", ".schedule"); len(errs) == 0 {
		t.Error("unknown time zone accepted")
	}
}

func TestValidateWarnsOnIneffectiveScheduleOptions(t *testing.T) {
	rep := runCheckPipelines(schedulePipeline(config.PipelineConfig{Schedule: "1h", Timezone: "UTC", CatchUp: true}))
	if len(findingsAt(rep, "warn", ".timezone")) == 0 || len(findingsAt(rep, "warn", ".catch_up")) == 0 {
		t.Errorf("expected timezone and catch_up warnings for an interval, got %+v", rep.Findings)
	}
	rep = runCheckPipelines(schedulePipeline(config.PipelineConfig{Schedule: "manual", PauseAfterFailures: 3}))
	if len(findingsAt(rep, "warn", ".pause_after_failures")) == 0 {
		t.Errorf("expected pause_after_failures warning on a manual pipeline, got %+v", rep.Findings)
	}
	rep = runCheckPipelines(schedulePipeline(config.PipelineConfig{Schedule: "5m", PauseAfterFailures: -1}))
	if len(findingsAt(rep, "error", ".pause_after_failures")) == 0 {
		t.Errorf("negative pause_after_failures accepted: %+v", rep.Findings)
	}
}

func TestValidateBudgetAlertsAndShutdownGrace(t *testing.T) {
	cfg := &config.Config{}
	cfg.Budgets.PerDayCost = 20
	cfg.Budgets.AlertAt = []float64{0.5, 0.8, 1.2, 0, 0.8}
	cfg.Timeouts.ShutdownGrace = "-5s"
	rep := &validateReport{}
	checkBudgetAlerts(cfg, rep)
	checkTimeouts(cfg, rep)
	if n := len(findingsAt(rep, "error", "budgets.alert_at")); n != 2 {
		t.Errorf("want 2 alert_at errors (1.2 and 0), got %d: %+v", n, rep.Findings)
	}
	if len(findingsAt(rep, "warn", "budgets.alert_at")) != 1 {
		t.Errorf("want a duplicate warning, got %+v", rep.Findings)
	}
	if len(findingsAt(rep, "error", "timeouts.shutdown_grace")) != 1 {
		t.Errorf("negative shutdown_grace accepted: %+v", rep.Findings)
	}

	noCap := &config.Config{}
	noCap.Budgets.AlertAt = []float64{0.8}
	rep = &validateReport{}
	checkBudgetAlerts(noCap, rep)
	if len(findingsAt(rep, "warn", "budgets.alert_at")) != 1 {
		t.Errorf("alerts without a daily cap should warn, got %+v", rep.Findings)
	}
}

// An approval step whose run ends before its approval window is flagged; a
// pipeline without one, or a run long enough, is not.
func TestValidatePipelineTotalShorterThanApprovalWindow(t *testing.T) {
	withApproval := config.PipelineConfig{Name: "with-approval", Steps: []config.StepConfig{{Name: "ok", Type: "approval"}}}
	noApproval := config.PipelineConfig{Name: "plain", Steps: []config.StepConfig{{Name: "send", Type: "deterministic"}}}
	for _, c := range []struct {
		name       string
		total, win string
		pipes      []config.PipelineConfig
		warn       bool
	}{
		{"defaults", "", "", []config.PipelineConfig{withApproval}, true},
		{"shipped config", "5m", "4h", []config.PipelineConfig{noApproval, withApproval}, true},
		{"run long enough", "5h", "4h", []config.PipelineConfig{withApproval}, false},
		{"equal", "30m", "30m", []config.PipelineConfig{withApproval}, true},
		{"room for the steps before", "31m", "30m", []config.PipelineConfig{withApproval}, false},
		{"no approval step", "5m", "4h", []config.PipelineConfig{noApproval}, false},
	} {
		cfg := &config.Config{Pipelines: c.pipes}
		cfg.Timeouts.PipelineTotal, cfg.Timeouts.OperatorApproval = c.total, c.win
		rep := &validateReport{}
		checkTimeouts(cfg, rep)
		if got := len(findingsAt(rep, "warn", "timeouts.pipeline_total")) == 1; got != c.warn {
			t.Errorf("%s: warning %v, want %v: %+v", c.name, got, c.warn, rep.Findings)
		}
	}
}

// escalate_after must be a duration the engine can arm, shorter than the
// wait it interrupts; escalate_to alone notifies nobody.
func TestValidateEscalation(t *testing.T) {
	for _, c := range []struct {
		name, after, total string
		to                 []int64
		level, field       string
	}{
		{"typo", "30 min", "", nil, "error", ".escalate_after"},
		{"negative", "-5m", "", nil, "error", ".escalate_after"},
		{"zero", "0s", "", nil, "warn", ".escalate_after"},
		{"past the approval window", "5h", "6h", nil, "warn", ".escalate_after"},
		{"past the run deadline", "10m", "", nil, "warn", ".escalate_after"},
		{"escalate_to alone", "", "", []int64{9}, "warn", ".escalate_to"},
		{"armed", "30m", "6h", []int64{9}, "", ""},
		{"none", "", "", nil, "", ""},
	} {
		cfg := &config.Config{}
		cfg.Timeouts.OperatorApproval, cfg.Timeouts.PipelineTotal = "4h", c.total
		st := config.StepConfig{Name: "ok", Type: "approval", EscalateAfter: c.after, EscalateTo: c.to}
		rep := &validateReport{}
		checkEscalation(cfg, st, "pipelines[0].steps[0:ok]", rep)
		if c.level == "" {
			if len(rep.Findings) != 0 {
				t.Errorf("%s: want no finding, got %+v", c.name, rep.Findings)
			}
			continue
		}
		if len(rep.Findings) != 1 || len(findingsAt(rep, c.level, c.field)) != 1 {
			t.Errorf("%s: want one %s at %s, got %+v", c.name, c.level, c.field, rep.Findings)
		}
	}
}

// The step check runs for every approval step of every pipeline.
func TestValidatePipelinesCheckEscalation(t *testing.T) {
	cfg := &config.Config{Pipelines: []config.PipelineConfig{{Name: "p", Schedule: "manual", Steps: []config.StepConfig{
		{Name: "ok", Type: "approval", Channel: "telegram", EscalateAfter: "30 min"},
	}}}}
	rep := runCheckPipelines(cfg)
	if len(findingsAt(rep, "error", "steps[0:ok].escalate_after")) != 1 {
		t.Errorf("an unparsable escalate_after is an error: %+v", rep.Findings)
	}
}
