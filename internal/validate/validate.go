package validate

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/renezander030/draftcat/internal/channels"
	"github.com/renezander030/draftcat/internal/config"
	"github.com/renezander030/draftcat/internal/outputschema"
	"github.com/renezander030/draftcat/internal/schedule"
	skillsapi "github.com/renezander030/draftcat/internal/skills"
)

// validKnownActions mirrors the deterministic action switch in runPipeline.
// Keep in sync when new actions are added.
var validKnownActions = map[string]string{
	"":                         "pass-through",
	"whatsapp_intake":          "normalize a WhatsApp inbound payload into input/whatsapp_* fields",
	"gmail_unread":             "fetch unread Gmail messages",
	"notify":                   "send last ai_output to operator channel",
	"ghl_new_contacts":         "fetch new GoHighLevel contacts",
	"ghl_stale_opportunities":  "fetch stale GHL opportunities (requires vars.pipeline_id)",
	"ghl_unread_conversations": "fetch unread GHL conversations",
	"pdf_extract":              "parse a PDF into text + per-fragment bounding boxes (requires vars.path or data.pdf_path)",
	"pdf_verify_cite":          "resolve <cite> tags in ai_raw against the parsed PDF (optional vars.fail_on_unresolved)",
	"http_request":             "send one approved HTTP request with a credential from auth_env (requires vars.url and an approval step before it)",
}

var validStepTypes = map[string]bool{
	"deterministic": true,
	"ai":            true,
	"approval":      true,
}

// Implemented operator channels come from internal/channels, which the engine
// reads too. Keeping a second list here is what let `channel: slack` pass
// validation for a channel that was never built.

// relayedSurfaces are names an operator may write for a surface that draftcat
// reaches only through the `relay` channel. They stay errors, since the engine
// would never route to them; the message points at the relay that does.
var relayedSurfaces = map[string]string{
	"slack": "contrib/slack-relay",
	"teams": "contrib/teams-relay",
}

type validateFinding struct {
	Level   string `json:"level"`
	Path    string `json:"path"`
	Message string `json:"message"`
}

type validateReport struct {
	Findings []validateFinding `json:"findings"`
}

func (r *validateReport) errf(path, format string, args ...interface{}) {
	r.Findings = append(r.Findings, validateFinding{Level: "error", Path: path, Message: fmt.Sprintf(format, args...)})
}

func (r *validateReport) warnf(path, format string, args ...interface{}) {
	r.Findings = append(r.Findings, validateFinding{Level: "warn", Path: path, Message: fmt.Sprintf(format, args...)})
}

func (r *validateReport) errors() int {
	n := 0
	for _, f := range r.Findings {
		if f.Level == "error" {
			n++
		}
	}
	return n
}

// Run is the entry point for `draftcat validate`.
func Run(args []string) int {
	configPath := "config.yaml"
	skillsDir := "skills"
	strict := false
	jsonOut := false

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "-strict", "--strict":
			strict = true
		case "-json", "--json":
			jsonOut = true
		case "-config", "--config":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "validate: --config requires a path")
				return 2
			}
			configPath = args[i+1]
			i++
		case "-skills", "--skills":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "validate: --skills requires a path")
				return 2
			}
			skillsDir = args[i+1]
			i++
		case "-h", "--help", "help":
			fmt.Println("Usage: draftcat validate [--config path] [--skills dir] [--strict] [--json]")
			fmt.Println("\nLints config.yaml + skills/*.yaml. Exits 1 on errors, or on any finding under --strict.")
			return 0
		default:
			fmt.Fprintf(os.Stderr, "validate: unknown option %q\n", a)
			return 2
		}
	}

	rep := &validateReport{}

	cfgData, err := os.ReadFile(configPath)
	if err != nil {
		rep.errf("config", "failed to read %s: %v", configPath, err)
		return printValidateReport(rep, jsonOut, strict)
	}
	var cfg config.Config
	if err := yaml.Unmarshal(cfgData, &cfg); err != nil {
		rep.errf("config", "failed to parse %s: %v", configPath, err)
		return printValidateReport(rep, jsonOut, strict)
	}

	runChecks(&cfg, skillsDir, rep)

	return printValidateReport(rep, jsonOut, strict)
}

// runChecks is the shared check body behind both `draftcat validate` and the
// engine's startup gate, so the two can never drift into disagreeing about
// what a valid config is.
func runChecks(cfg *config.Config, skillsDir string, rep *validateReport) {
	skills := loadSkillsForValidate(skillsDir, rep)
	checkConfigSecurity(cfg, rep)
	checkTimeouts(cfg, rep)
	checkBudgetAlerts(cfg, rep)
	checkReserveMaxCost(cfg, rep)
	checkPromptCache(cfg, rep)
	checkReceiptAnchor(cfg, rep)
	checkVoiceCallCaps(cfg, rep)
	checkRolesToModels(cfg, rep)
	checkEnvVars(cfg, rep)
	checkPipelines(cfg, skills, skillsDir, rep)
	checkOrphanedSkills(cfg, skills, rep)
	checkSecretsHygiene(rep)
}

// Finding is one validation result surfaced to the engine at startup.
type Finding struct {
	Level   string // "error" | "warn"
	Path    string
	Message string
}

// CheckAtStartup runs the same checks as `draftcat validate` against an
// already-parsed config and returns the findings.
//
// Validation used to be opt-in: thorough, but only if someone remembered to run
// it. A config with a typo'd role or an unimplemented channel booted happily and
// failed hours later at step-run time, which is the worst moment to discover it
// — mid-pipeline, with a half-finished action and an operator who did not cause
// the problem. Running it on the boot path turns a 3am runtime failure into a
// startup refusal.
//
// The engine treats errors as fatal and warnings as logged. Returned rather than
// printed so the caller controls presentation.
func CheckAtStartup(cfg *config.Config, skillsDir string) []Finding {
	rep := &validateReport{}
	runChecks(cfg, skillsDir, rep)
	out := make([]Finding, 0, len(rep.Findings))
	for _, f := range rep.Findings {
		out = append(out, Finding(f))
	}
	return out
}

// Summary is the verdict on a set of findings for a caller that reports
// counts rather than the list: errors, warnings, and the first error as
// "path: message".
type Summary struct {
	Errors     int
	Warnings   int
	FirstError string
}

// Summarize counts findings by level; anything that is not an error is a
// warning.
func Summarize(findings []Finding) Summary {
	var s Summary
	for _, f := range findings {
		if f.Level != "error" {
			s.Warnings++
			continue
		}
		if s.Errors == 0 {
			s.FirstError = f.Path + ": " + f.Message
		}
		s.Errors++
	}
	return s
}

func loadSkillsForValidate(skillsDir string, rep *validateReport) map[string]*skillsapi.SkillDef {
	skills := map[string]*skillsapi.SkillDef{}
	skillFiles, _ := filepath.Glob(filepath.Join(skillsDir, "*.yaml"))
	if len(skillFiles) == 0 {
		rep.warnf("skills/", "no *.yaml files found in %s", skillsDir)
		return skills
	}
	for _, f := range skillFiles {
		base := filepath.Base(f)
		data, err := os.ReadFile(f)
		if err != nil {
			rep.errf("skills/"+base, "read failed: %v", err)
			continue
		}
		var s skillsapi.SkillDef
		if err := yaml.Unmarshal(data, &s); err != nil {
			rep.errf("skills/"+base, "parse failed: %v", err)
			continue
		}
		if s.Name == "" {
			rep.errf("skills/"+base, "missing required 'name'")
			continue
		}
		if s.Prompt == "" {
			rep.errf("skills/"+s.Name, "missing 'prompt'")
		}
		checkOutputSchema(s.OutputSchema, "skills/"+s.Name, rep)
		if _, dup := skills[s.Name]; dup {
			rep.errf("skills/"+s.Name, "duplicate skill name (also defined in another file)")
		}
		skills[s.Name] = &s
	}
	return skills
}

func checkConfigSecurity(cfg *config.Config, rep *validateReport) {
	if cfg.Telegram.Security.MaxInputLength <= 0 {
		rep.errf("telegram.security.max_input_length", "must be set and > 0 (engine refuses to start without it)")
	}
	if cfg.Telegram.Security.RateLimit <= 0 {
		rep.errf("telegram.security.rate_limit", "must be set and > 0 (engine refuses to start without it)")
	}
	if d := cfg.Telegram.Digest; d != nil {
		if _, err := schedule.ParseDaily(d.At, d.Timezone); err != nil {
			rep.errf("telegram.digest", "%v", err)
		}
	}
	checkRelay(cfg, rep)
	checkApprovalPolicy(cfg, rep)
	checkModelPolicy(cfg, rep)
	checkToolGate(cfg, rep)
	if len(cfg.Telegram.Security.AllowedUsers) == 0 {
		rep.warnf("telegram.security.allowed_users", "empty — channel will accept no operator")
	}
	if cfg.Webhook.Enabled {
		if cfg.Webhook.SecretEnv == "" {
			rep.errf("webhook.secret_env", "must be set when webhook.enabled (engine refuses to start an unauthenticated trigger)")
		} else if os.Getenv(cfg.Webhook.SecretEnv) == "" {
			rep.warnf("webhook.secret_env", "env var %s is empty (engine will refuse to start at runtime)", cfg.Webhook.SecretEnv)
		}
	}
	if cfg.Observ.OTLP.Enabled && cfg.Observ.OTLP.Endpoint == "" {
		rep.errf("observability.otlp.endpoint", "must be set when observability.otlp.enabled (nothing to export to)")
	}
}

func checkModelPolicy(cfg *config.Config, rep *validateReport) {
	seen := map[string]bool{}
	for i, rule := range cfg.ModelPolicy.Rules {
		p := fmt.Sprintf("model_policy.rules[%d]", i)
		if strings.TrimSpace(rule.ID) == "" {
			rep.errf(p+".id", "rule id is required")
		} else if seen[rule.ID] {
			rep.errf(p+".id", "duplicate rule id %q", rule.ID)
		}
		seen[rule.ID] = true
		switch strings.ToLower(strings.TrimSpace(rule.Phase)) {
		case "input", "output", "both":
		default:
			rep.errf(p+".phase", "must be input, output, or both")
		}
		switch strings.ToLower(strings.TrimSpace(rule.Action)) {
		case "deny", "review":
		default:
			rep.errf(p+".action", "must be deny or review")
		}
		if rule.Pattern == "" {
			rep.errf(p+".pattern", "pattern is required")
		} else if _, err := regexp.Compile(rule.Pattern); err != nil {
			rep.errf(p+".pattern", "does not compile: %v", err)
		}
		for _, role := range rule.Roles {
			if _, ok := cfg.Roles[role]; !ok {
				rep.errf(p+".roles", "role %q is not declared in roles", role)
			}
		}
	}
	if cfg.ModelPolicy.MaxPreviewChars < 0 {
		rep.errf("model_policy.max_preview_chars", "must be 0 (default) or positive")
	}
}

func checkTimeouts(cfg *config.Config, rep *validateReport) {
	for label, val := range map[string]string{
		"timeouts.ai_call":           cfg.Timeouts.AICall,
		"timeouts.operator_approval": cfg.Timeouts.OperatorApproval,
		"timeouts.pipeline_total":    cfg.Timeouts.PipelineTotal,
		"timeouts.shutdown_grace":    cfg.Timeouts.ShutdownGrace,
	} {
		if val == "" {
			continue
		}
		if d, err := time.ParseDuration(val); err != nil {
			rep.errf(label, "invalid duration %q: %v", val, err)
		} else if d < 0 {
			rep.errf(label, "duration %q must not be negative", val)
		}
	}
	// An approval step waits inside its run, after the steps before it, so
	// timeouts.pipeline_total ends the wait first unless it is longer than the
	// approval window; an equal value still cuts the window short.
	total, window := cfg.Timeouts.PipelineTotalWindow(), cfg.Timeouts.OperatorApprovalWindow()
	if total <= 0 || total > window {
		return
	}
	for _, p := range cfg.Pipelines {
		for _, st := range p.Steps {
			if st.Type == "approval" {
				rep.warnf("timeouts.pipeline_total", "%s is no longer than the %s approval window (timeouts.operator_approval), so it leaves no time for the steps before the approval: an unanswered approval in pipeline %q fails when the run reaches %s, before its window ends", total, window, p.Name, total)
				return
			}
		}
	}
}

// checkEscalation checks an approval step's reminder: a duration the engine
// can arm, and one shorter than the wait it is meant to interrupt. The engine
// skips a reminder it cannot arm without failing the run, so this is where a
// typo surfaces.
func checkEscalation(cfg *config.Config, st config.StepConfig, spath string, rep *validateReport) {
	if strings.TrimSpace(st.EscalateAfter) == "" {
		if len(st.EscalateTo) > 0 {
			rep.warnf(spath+".escalate_to", "has no effect without escalate_after; nobody is notified")
		}
		return
	}
	after, err := time.ParseDuration(strings.TrimSpace(st.EscalateAfter))
	window := cfg.Timeouts.OperatorApprovalWindow()
	if total := cfg.Timeouts.PipelineTotalWindow(); total > 0 && total < window {
		window = total
	}
	switch {
	case err != nil:
		rep.errf(spath+".escalate_after", "invalid duration %q: %v (e.g. 30m)", st.EscalateAfter, err)
	case after < 0:
		rep.errf(spath+".escalate_after", "duration %q must not be negative", st.EscalateAfter)
	case after == 0:
		rep.warnf(spath+".escalate_after", "0 sends no reminder; leave it empty or set a duration such as 30m")
	case after >= window:
		rep.warnf(spath+".escalate_after", "%s is not shorter than the %s the gate can wait; the reminder never fires", after, window)
	}
}

func checkBudgetAlerts(cfg *config.Config, rep *validateReport) {
	seen := map[float64]bool{}
	for i, f := range cfg.Budgets.AlertAt {
		p := fmt.Sprintf("budgets.alert_at[%d]", i)
		if !(f > 0 && f < 1) {
			rep.errf(p, "%v is not a fraction between 0 and 1 (e.g. 0.8 for 80%%)", f)
			continue
		}
		if seen[f] {
			rep.warnf(p, "duplicate threshold %v", f)
		}
		seen[f] = true
	}
	pipelineCaps := false
	for _, p := range cfg.Pipelines {
		pipelineCaps = pipelineCaps || p.Budget.Capped()
	}
	if len(cfg.Budgets.AlertAt) > 0 && cfg.Budgets.PerDayTokens <= 0 && cfg.Budgets.PerDayCost <= 0 && !pipelineCaps {
		rep.warnf("budgets.alert_at", "set per_day_tokens or per_day_cost; alerts are fractions of a daily cap")
	}
}

// checkReceiptAnchor checks the scheduled receipt anchor: a schedule it can
// keep, and somewhere to put the anchor. An anchor file next to the state
// store shares its host and disk, so whoever can rewrite the receipts can
// rewrite the anchors too.
func checkReceiptAnchor(cfg *config.Config, rep *validateReport) {
	a := cfg.Receipts.Anchor
	if a == nil {
		return
	}
	const p = "receipts.anchor"
	if _, err := a.Schedule(); err != nil {
		rep.errf(p, "%v", err)
	} else if strings.TrimSpace(a.Every) != "" && strings.TrimSpace(a.Timezone) != "" {
		rep.warnf(p+".timezone", "applies to at only; every runs on its interval")
	}
	file := strings.TrimSpace(a.File)
	if file == "" {
		if !a.Notify {
			rep.errf(p, "set file or notify: true; without either the anchor is kept nowhere")
		}
		return
	}
	absFile, ferr := filepath.Abs(file)
	absState, serr := filepath.Abs(cfg.StatePath())
	if ferr != nil || serr != nil {
		return
	}
	switch absFile {
	case absState, absState + "-wal", absState + "-shm", absState + "-journal":
		rep.errf(p+".file", "%s is the state store itself", file)
		return
	}
	if info, err := os.Stat(absFile); err == nil && info.IsDir() {
		rep.errf(p+".file", "%s is a directory; name the file the anchors are appended to", file)
		return
	}
	if rel, err := filepath.Rel(filepath.Dir(absState), absFile); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		rep.warnf(p+".file", "%s sits in the state directory, on the same host and disk as the receipts it anchors; keep it on another disk or host", file)
	}
}

// checkReserveMaxCost warns where reserve_max_cost cannot reserve: no cost cap
// to reserve against, or a capped role whose model has no prices (its
// reservation is 0, so that call is a stop on settled spend as before). A
// model marked free has no prices on purpose and is not named.
func checkReserveMaxCost(cfg *config.Config, rep *validateReport) {
	unpriced := func(role string) bool {
		m, ok := cfg.Models[cfg.Roles[role]]
		return ok && !m.Priced() && !m.Free
	}
	warnRoles := func(path string, roles map[string]bool) {
		names := make([]string, 0, len(roles))
		for r := range roles {
			names = append(names, r)
		}
		sort.Strings(names)
		for _, r := range names {
			if unpriced(r) {
				rep.warnf(path, "role %q uses model %q without cost_per_1k_input/output; its calls reserve nothing", r, cfg.Roles[r])
			}
		}
	}
	if cfg.Budgets.ReserveMaxCost {
		if cfg.Budgets.PerDayCost <= 0 {
			rep.warnf("budgets.reserve_max_cost", "set per_day_cost; the reservation is held against that cap")
		} else {
			all := map[string]bool{}
			for r := range cfg.Roles {
				all[r] = true
			}
			warnRoles("budgets.reserve_max_cost", all)
		}
	}
	for i, p := range cfg.Pipelines {
		if !p.Budget.ReserveMaxCost {
			continue
		}
		path := fmt.Sprintf("pipelines[%d:%s].budget.reserve_max_cost", i, p.Name)
		if p.Budget.PerDayCost <= 0 {
			rep.warnf(path, "set per_day_cost; the reservation is held against that cap")
			continue
		}
		roles := map[string]bool{}
		for _, st := range p.Steps {
			if st.Type == "ai" && st.Role != "" {
				roles[st.Role] = true
			}
		}
		warnRoles(path, roles)
	}
}

// checkPromptCache warns where prompt_cache is set but no marker is sent: it
// applies to anthropic/ models on OpenRouter only.
func checkPromptCache(cfg *config.Config, rep *validateReport) {
	names := make([]string, 0, len(cfg.Models))
	for n := range cfg.Models {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		m := cfg.Models[n]
		if m.PromptCache && !cfg.Provider.CachesPrompt(m) {
			rep.warnf("models."+n+".prompt_cache", "has no effect: prompt caching is sent for anthropic/ models on OpenRouter only")
		}
		if m.Free && m.Priced() {
			rep.errf("models."+n+".free", "a free model carries no cost_per_1k_input or cost_per_1k_output")
		}
	}
}

func checkRolesToModels(cfg *config.Config, rep *validateReport) {
	for role, model := range cfg.Roles {
		if _, ok := cfg.Models[model]; !ok {
			rep.errf("roles."+role, "model %q is not declared in models:", model)
		}
	}
}

func checkEnvVars(cfg *config.Config, rep *validateReport) {
	if cfg.Provider.APIKeyEnv != "" && os.Getenv(cfg.Provider.APIKeyEnv) == "" {
		rep.warnf("provider.api_key_env", "env var %s is empty (engine will refuse to start at runtime)", cfg.Provider.APIKeyEnv)
	}
	if cfg.Telegram.TokenEnv != "" && os.Getenv(cfg.Telegram.TokenEnv) == "" {
		rep.warnf("telegram.token_env", "env var %s is empty", cfg.Telegram.TokenEnv)
	}
	if cfg.GHL.APIKeyEnv != "" && os.Getenv(cfg.GHL.APIKeyEnv) == "" {
		rep.warnf("gohighlevel.api_key_env", "env var %s is empty", cfg.GHL.APIKeyEnv)
	}
}

func checkPipelines(cfg *config.Config, skills map[string]*skillsapi.SkillDef, skillsDir string, rep *validateReport) {
	seen := map[string]bool{}
	for pi, p := range cfg.Pipelines {
		path := fmt.Sprintf("pipelines[%d:%s]", pi, p.Name)
		if p.Name == "" {
			rep.errf(path, "missing 'name'")
		}
		if seen[p.Name] {
			rep.errf(path, "duplicate pipeline name %q", p.Name)
		}
		seen[p.Name] = true

		// A pipeline with no steps is almost always a half-finished edit or a
		// YAML indentation slip. It schedules, runs, and does nothing, which
		// looks like success — so it is an error, not a warning.
		if len(p.Steps) == 0 {
			rep.errf(path+".steps", "pipeline has no steps — it would run and do nothing")
		}

		switch p.Schedule {
		case "", "manual":
			// operator /run only
		case "webhook":
			if !cfg.Webhook.Enabled {
				rep.warnf(path+".schedule", "schedule 'webhook' but webhook.enabled is false — this pipeline can never be triggered")
			}
		default:
			sc, err := schedule.Parse(p.Schedule, p.Timezone)
			if err != nil {
				rep.errf(path+".schedule", "invalid schedule %q: %v (use e.g. '30m', '0 8 * * 1-5', '@daily', 'manual', or 'webhook')", p.Schedule, err)
			} else if sc.IsInterval() {
				if p.Timezone != "" {
					rep.warnf(path+".timezone", "timezone applies to calendar schedules only; interval %q ignores it", p.Schedule)
				}
				if p.CatchUp {
					rep.warnf(path+".catch_up", "catch_up applies to calendar schedules only; intervals always continue from the last run")
				}
			}
		}
		if p.Timezone != "" && !schedule.IsTimer(p.Schedule) {
			rep.warnf(path+".timezone", "timezone has no effect on schedule %q", p.Schedule)
		}
		if p.PauseAfterFailures < 0 {
			rep.errf(path+".pause_after_failures", "must be 0 (never pause) or a positive count, got %d", p.PauseAfterFailures)
		} else if p.PauseAfterFailures > 0 && !schedule.IsTimer(p.Schedule) {
			rep.warnf(path+".pause_after_failures", "applies to timer schedules only; schedule %q is never paused automatically", p.Schedule)
		}

		if len(p.InputSchema) > 0 {
			for _, finding := range outputschema.Check(p.InputSchema) {
				rep.errf(path+".input_schema."+finding.Field, "%s", finding.Message)
			}
			if p.Schedule != "webhook" {
				rep.warnf(path+".input_schema", "applies to webhook pipelines only; schedule %q never receives a request body", p.Schedule)
			}
		}

		aiSteps := 0
		aiCalls := 0
		for si, st := range p.Steps {
			spath := fmt.Sprintf("%s.steps[%d:%s]", path, si, st.Name)
			if st.Name == "" {
				rep.errf(spath, "missing 'name'")
			}
			if !validStepTypes[st.Type] {
				rep.errf(spath+".type", "invalid type %q%s (must be one of: deterministic, ai, approval)",
					st.Type, didYouMean(st.Type, stepTypeNames()))
				continue
			}
			switch st.Type {
			case "deterministic":
				if _, ok := validKnownActions[st.Action]; !ok {
					rep.errf(spath+".action", "unknown action %q%s (known: %s)",
						st.Action, didYouMean(st.Action, knownActionNames()), strings.Join(knownActionNames(), ", "))
				}
				if st.Action == "http_request" {
					checkHTTPRequestStep(p.Steps, si, spath, rep)
				}
				if st.Action == "ghl_stale_opportunities" && st.Vars["pipeline_id"] == "" {
					rep.errf(spath+".vars.pipeline_id", "ghl_stale_opportunities requires vars.pipeline_id")
				}
				if strings.HasPrefix(st.Action, "gmail_") && cfg.Gmail.TokenPath == "" {
					rep.warnf(spath, "uses %s but gmail.token_path is empty", st.Action)
				}
				if strings.HasPrefix(st.Action, "ghl_") && cfg.GHL.APIKeyEnv == "" && cfg.GHL.TokenPath == "" {
					rep.warnf(spath, "uses %s but neither gohighlevel.api_key_env nor token_path is set", st.Action)
				}
			case "ai":
				aiSteps++
				aiCalls++
				hasSchema := len(st.OutputSchema) > 0
				if sk, ok := skills[st.Skill]; ok && len(sk.OutputSchema) > 0 {
					hasSchema = true
				}
				if hasSchema {
					aiCalls += st.OutputRetriesOrDefault()
				}
				checkOutputSchema(st.OutputSchema, spath, rep)
				checkOutputRetries(st, skills, spath, rep)
				if st.Skill == "" && st.Prompt == "" {
					rep.errf(spath, "ai step needs either 'skill' or inline 'prompt'")
				}
				if st.Skill != "" {
					sk, ok := skills[st.Skill]
					if !ok {
						rep.errf(spath+".skill", "skill %q not found in %s/", st.Skill, skillsDir)
					} else {
						for _, v := range extractTemplateVars(sk.Prompt) {
							if _, supplied := st.Vars[v]; supplied {
								continue
							}
							if isCommonDataKey(v) {
								continue
							}
							rep.warnf(spath+".vars", "skill %q references {{%s}}, not in vars and not a known upstream data key", st.Skill, v)
						}
					}
				}
				role := st.Role
				if role == "" && st.Skill != "" {
					if sk, ok := skills[st.Skill]; ok {
						role = sk.Role
					}
				}
				if role != "" {
					if _, ok := cfg.Roles[role]; !ok {
						rep.errf(spath+".role", "role %q is not declared in roles:", role)
					}
				}
			case "approval":
				if st.Mode != "" && st.Mode != "hitl" {
					rep.warnf(spath+".mode", "only 'hitl' is supported (got %q)", st.Mode)
				}
				checkEscalation(cfg, st, spath, rep)
				// An unimplemented channel is an ERROR, not a warning. The
				// engine routes approvals to the one channel it is running;
				// naming any other means the operator would be watching a
				// channel the draft never reaches, while validate said OK.
				if st.Channel == "" {
					rep.errf(spath+".channel", "approval step requires 'channel'")
				} else if relayDir, ok := relayedSurfaces[st.Channel]; ok {
					rep.errf(spath+".channel", "channel %q is not implemented in draftcat — reach it with 'channel: relay' and the hitl/v0 relay in %s (see docs/hitl-protocol.md)",
						st.Channel, relayDir)
				} else if !channels.IsImplemented(st.Channel) {
					rep.errf(spath+".channel", "channel %q is not implemented — approvals cannot be routed there (implemented: %s)",
						st.Channel, strings.Join(knownApprovalChannels(), ", "))
				}
				// Quorum (N-of-M) validation, counted against the operator pool
				// of the channel the step actually names — the relay keeps its
				// own operator list, so validating a relay step against the
				// Telegram allow-list would reject satisfiable gates and accept
				// unsatisfiable ones.
				if st.Quorum < 0 {
					rep.errf(spath+".quorum", "quorum must be >= 0 (got %d)", st.Quorum)
				}
				pool := len(cfg.Telegram.Security.AllowedUsers)
				if st.Channel == channels.Relay {
					pool = len(cfg.Relay.Security.AllowedUsers)
				}
				if st.Quorum > pool {
					rep.errf(spath+".quorum", "quorum %d exceeds the %d allowed operator(s) on channel %q — unsatisfiable",
						st.Quorum, pool, st.Channel)
				}
				if st.Quorum >= 2 && st.Channel != channels.Telegram && st.Channel != channels.Relay {
					rep.errf(spath+".quorum", "quorum >= 2 requires channel 'telegram' or 'relay' (only these implement multi-operator approval), got %q", st.Channel)
				}
				if st.Channel == channels.Relay && !cfg.Relay.Enabled() {
					rep.errf(spath+".channel", "step routes to channel 'relay' but no relay is configured (set relay.url)")
				}
				// Approver scoping: a step can only narrow the channel's allowed
				// users, never widen them, and must leave enough approvers to
				// satisfy its own quorum — otherwise the gate hangs until the
				// approval timeout instead of failing at startup.
				checkApprovers(cfg, st, spath, rep)
			}
		}

		checkPipelineBudget(p, path, aiSteps, rep)

		if cfg.Budgets.PerStepTokens > 0 && cfg.Budgets.PerPipelineTokens > 0 && aiCalls > 0 {
			if cfg.Budgets.PerStepTokens*aiCalls > cfg.Budgets.PerPipelineTokens {
				rep.warnf(path, "per_step_tokens × %d ai call(s), including output retries, = %d exceeds per_pipeline_tokens = %d (pipeline may halt mid-run)",
					aiCalls, cfg.Budgets.PerStepTokens*aiCalls, cfg.Budgets.PerPipelineTokens)
			}
		}
	}
}

// checkPipelineBudget validates a pipeline's own daily caps. Negative or
// non-finite caps are errors; a cap on a pipeline without ai steps is a warning
// because no model call of that pipeline is admitted against it.
func checkPipelineBudget(p config.PipelineConfig, path string, aiSteps int, rep *validateReport) {
	b := p.Budget
	if b.PerDayTokens < 0 {
		rep.errf(path+".budget.per_day_tokens", "must be 0 (no cap) or a positive token count, got %d", b.PerDayTokens)
	}
	if b.PerDayCost < 0 || math.IsNaN(b.PerDayCost) || math.IsInf(b.PerDayCost, 0) {
		rep.errf(path+".budget.per_day_cost", "must be 0 (no cap) or a positive amount, got %v", b.PerDayCost)
	}
	if b.Capped() && aiSteps == 0 {
		rep.warnf(path+".budget", "pipeline has no ai steps; its daily budget never applies")
	}
}

// checkRelay validates the hitl/v0 relay channel. Every finding here is an
// error rather than a warning for the same reason the channel allow-list is an
// error: a misconfigured relay does not fail loudly at the gate, it fails as an
// approval request nobody receives, which looks identical to an operator who is
// simply slow to answer. See docs/hitl-protocol.md.
func checkRelay(cfg *config.Config, rep *validateReport) {
	if !cfg.Relay.Enabled() {
		// Operators listed with no relay URL is a config half-written; the
		// channel is off and those operators can approve nothing.
		if len(cfg.Relay.Operators) > 0 {
			rep.warnf("relay.url", "relay operators are configured but relay.url is empty — the relay channel is off")
		}
		return
	}
	if strings.TrimSpace(cfg.Relay.SecretEnv) == "" {
		rep.errf("relay.secret_env", "required when relay.url is set — dispatches and decisions are both HMAC-signed")
	} else if os.Getenv(cfg.Relay.SecretEnv) == "" {
		rep.errf("relay.secret_env", "env var %q is empty — the relay secret must be set for the channel to start", cfg.Relay.SecretEnv)
	}
	if strings.TrimSpace(cfg.Relay.PublicURL) == "" {
		rep.errf("relay.public_url", "required when relay.url is set — the relay cannot post a decision back to a loopback address")
	} else if !strings.HasPrefix(cfg.Relay.PublicURL, "http://") && !strings.HasPrefix(cfg.Relay.PublicURL, "https://") {
		rep.errf("relay.public_url", "must be an absolute http(s) URL (got %q)", cfg.Relay.PublicURL)
	}
	if !strings.HasPrefix(cfg.Relay.URL, "http://") && !strings.HasPrefix(cfg.Relay.URL, "https://") {
		rep.errf("relay.url", "must be an absolute http(s) URL (got %q)", cfg.Relay.URL)
	}
	if len(cfg.Relay.Operators) == 0 {
		rep.errf("relay.operators", "at least one operator (id + identity) is required — the gate would admit no approver")
	}
	seenID := map[int64]bool{}
	seenIdent := map[string]bool{}
	for i, op := range cfg.Relay.Operators {
		p := fmt.Sprintf("relay.operators[%d]", i)
		if op.ID == 0 {
			rep.errf(p+".id", "operator id must be non-zero (0 is reserved for system/timeout rows in the audit trail)")
		}
		if strings.TrimSpace(op.Identity) == "" {
			rep.errf(p+".identity", "operator identity is required — it is what the relay reports back and what the gate checks")
		}
		// Duplicates make membership ambiguous: two ids for one identity means
		// the audit trail cannot say which operator decided.
		if op.ID != 0 && seenID[op.ID] {
			rep.errf(p+".id", "duplicate operator id %d", op.ID)
		}
		if op.Identity != "" && seenIdent[op.Identity] {
			rep.errf(p+".identity", "duplicate operator identity %q", op.Identity)
		}
		seenID[op.ID] = true
		seenIdent[op.Identity] = true
	}
	// Every allowed user must map to a wire identity, or the gate silently
	// shrinks: the engine would present to fewer people than configured and a
	// quorum that looks satisfiable would hang until timeout.
	for _, id := range cfg.Relay.Security.AllowedUsers {
		if cfg.Relay.IdentityFor(id) == "" {
			rep.errf("relay.security.allowed_users",
				"operator %d has no matching relay.operators entry — it can never be presented to or counted", id)
		}
	}
	if len(cfg.Relay.Security.AllowedUsers) == 0 {
		rep.errf("relay.security.allowed_users", "empty — the relay channel would accept no operator")
	}
}

// checkApprovalPolicy validates auto-approve rules.
//
// A policy tier is a narrow, declared exemption. The failure mode worth
// guarding is the one where it quietly stops being narrow: a rule with no risk
// scope matches every non-high step in every pipeline, which is "no gate at
// all" written in a way that still looks like governance. That is an error, not
// a warning.
func checkApprovalPolicy(cfg *config.Config, rep *validateReport) {
	for i, rule := range cfg.Policy.AutoApprove {
		p := fmt.Sprintf("approval_policy.auto_approve[%d]", i)
		switch strings.ToLower(strings.TrimSpace(rule.Risk)) {
		case config.RiskLow, config.RiskNormal:
		case "":
			rep.errf(p+".risk", "required — an unscoped auto-approve rule matches every step and removes the gate entirely")
		case config.RiskHigh:
			rep.errf(p+".risk", "high-risk steps can never be auto-approved; remove the rule or lower the step's declared risk deliberately")
		default:
			rep.errf(p+".risk", "must be one of low, normal (got %q)", rule.Risk)
		}
		if rule.MaxCost < 0 {
			rep.errf(p+".max_cost", "must be >= 0 (got %.4f)", rule.MaxCost)
		}
		if rule.Pipeline != "" {
			if _, known := cfg.Pipeline(rule.Pipeline); !known {
				rep.errf(p+".pipeline", "no pipeline named %q — the rule can never match", rule.Pipeline)
			}
		}
		// A rule scoped to normal risk with no pipeline or step narrowing is
		// broad enough to deserve saying out loud, even though it is legal.
		if strings.EqualFold(rule.Risk, config.RiskNormal) && rule.Pipeline == "" && rule.Step == "" && rule.MaxCost == 0 {
			rep.warnf(p, "matches every normal-risk approval step in every pipeline — consider narrowing by pipeline, step or max_cost")
		}
	}
	// Steps must declare a risk value the policy can actually match on.
	for _, pl := range cfg.Pipelines {
		for _, st := range pl.Steps {
			if st.Risk == "" {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(st.Risk)) {
			case config.RiskLow, config.RiskNormal, config.RiskHigh:
			default:
				rep.errf(fmt.Sprintf("pipelines.%s.steps.%s.risk", pl.Name, st.Name),
					"must be one of low, normal, high (got %q)", st.Risk)
			}
		}
	}
}

// checkToolGate validates the tool-call gate allowlist.
func checkToolGate(cfg *config.Config, rep *validateReport) {
	if !cfg.ToolGate.Enabled {
		if len(cfg.ToolGate.Tools) > 0 {
			rep.warnf("tool_gate.enabled", "tools are listed but the tool gate is disabled — the endpoint is not served")
		}
		if cfg.ToolGate.Trip != nil {
			rep.warnf("tool_gate.trip", "set but the tool gate is disabled — nothing is counted")
		}
		if cfg.ToolGate.Shadow != nil {
			rep.warnf("tool_gate.shadow", "set but the tool gate is disabled — there are no calls to compare")
		}
		return
	}
	if !cfg.Webhook.Enabled {
		rep.errf("tool_gate.enabled", "requires webhook.enabled — the gate endpoint is served on the webhook listener")
	}
	if len(cfg.ToolGate.Tools) == 0 {
		rep.warnf("tool_gate.tools", "empty allowlist — every tool call will be denied")
	}
	for _, f := range []struct{ key, val string }{
		{"repeat_window", cfg.ToolGate.RepeatWindow},
		{"notify_window", cfg.ToolGate.NotifyWindow},
	} {
		v := strings.TrimSpace(f.val)
		if v == "" || v == "0" {
			continue
		}
		if d, err := time.ParseDuration(v); err != nil || d < 0 {
			rep.errf("tool_gate."+f.key, "must be a duration like 10m, or 0 to disable (got %q)", f.val)
		}
	}
	switch strings.ToLower(strings.TrimSpace(cfg.ToolGate.NotifyOutcomes)) {
	case "", "off", "failed", "all":
	default:
		rep.errf("tool_gate.notify_outcomes", "must be off, failed or all (got %q)", cfg.ToolGate.NotifyOutcomes)
	}
	if cfg.ToolGate.MaxRepeats < 0 {
		rep.errf("tool_gate.max_repeats", "must be 0 (no cap) or a positive count (got %d)", cfg.ToolGate.MaxRepeats)
	}
	checkGateTrip(cfg.ToolGate.Trip, rep)
	checkGateShadow(cfg, rep)
	seen := map[string]bool{}
	for i, t := range cfg.ToolGate.Tools {
		p := fmt.Sprintf("tool_gate.tools[%d]", i)
		if strings.TrimSpace(t.Name) == "" {
			rep.errf(p+".name", "tool name is required")
		}
		if seen[t.Name] {
			rep.errf(p+".name", "duplicate tool %q — the first entry would always win", t.Name)
		}
		seen[t.Name] = true
		switch strings.ToLower(strings.TrimSpace(t.Risk)) {
		case "", config.RiskLow, config.RiskNormal, config.RiskHigh:
		default:
			rep.errf(p+".risk", "must be one of low, normal, high (got %q)", t.Risk)
		}
		// A high-risk tool that anyone can call without a human is the exact
		// shape of the gap this gate exists to close.
		if strings.EqualFold(t.Risk, config.RiskHigh) && !t.RequireApproval {
			rep.errf(p+".require_approval", "tool %q is declared high risk but is allowed without approval", t.Name)
		}
		switch strings.ToLower(strings.TrimSpace(t.OnMismatch)) {
		case "", "approve", "deny":
		default:
			rep.errf(p+".on_mismatch", "must be approve or deny (got %q)", t.OnMismatch)
		}
		if t.OnMismatch != "" && len(t.Args) == 0 && t.DefinitionSHA256 == "" && t.DefinitionFile == "" {
			rep.warnf(p+".on_mismatch", "set without any args constraints — it never applies")
		}
		if t.RememberApproval && !t.RequireApproval {
			rep.warnf(p+".remember_approval", "tool %q never asks a human, so there is no approval to remember", t.Name)
		}
		if t.RememberApproval && strings.EqualFold(t.Risk, config.RiskHigh) {
			rep.errf(p+".remember_approval", "tool %q is high risk — every call must be decided by a human", t.Name)
		}
		if t.AllowGrants && strings.EqualFold(t.Risk, config.RiskHigh) {
			rep.errf(p+".allow_grants", "tool %q is high risk — every call must be decided by a human", t.Name)
		}
		if t.AllowGrants && !t.RequireApproval {
			rep.warnf(p+".allow_grants", "tool %q never asks a human, so a grant never applies", t.Name)
		}
		if v := t.ApprovalWindow; v != "" {
			if d, err := time.ParseDuration(v); err != nil || d < time.Second {
				rep.errf(p+".approval_window", "must be a duration of at least 1s like 2m or 8h (got %q) — leave it out to use timeouts.operator_approval", v)
			}
		}
		if t.MaxCallsPerDay != nil && *t.MaxCallsPerDay < 1 {
			rep.errf(p+".max_calls_per_day", "must be 1 or more (got %d) — leave a tool out of tool_gate.tools to refuse it", *t.MaxCallsPerDay)
		}
		if t.DefinitionSHA256 != "" && !definitionPinRE.MatchString(t.DefinitionSHA256) {
			rep.errf(p+".definition_sha256", "must look like sha256:<64 lowercase hex> (got %q) — `draftcat gate hash-definition` prints it", t.DefinitionSHA256)
		}
		if t.DefinitionFile != "" {
			checkDefinitionFile(t, p, rep)
		}
		checkArgConstraints(t, p, rep)
	}
	checkGateCallers(cfg.ToolGate, seen, rep)
	if env := strings.TrimSpace(cfg.ToolGate.ExecutionGrant.SecretEnv); env != "" && os.Getenv(env) == "" {
		rep.warnf("tool_gate.execution_grant.secret_env", "env var %s is empty — consumes return no execution grant", env)
	}
}

// checkDefinitionFile reads a rule's definition_file the way the engine does
// at start and on reload, so a file it would refuse is an error here first.
func checkDefinitionFile(t config.ToolRule, p string, rep *validateReport) {
	if t.DefinitionSHA256 != "" {
		rep.errf(p+".definition_file", "set definition_sha256 or definition_file, not both")
	}
	if _, err := config.ReadToolDefinition(t.DefinitionFile); err != nil {
		rep.errf(p+".definition_file", "%v", err)
	}
}

// checkGateTrip validates tool_gate.trip. One denial is not a pattern, and a
// window that is not a positive duration would never trip.
func checkGateTrip(t *config.GateTrip, rep *validateReport) {
	if t == nil {
		return
	}
	if t.Denials < 2 {
		rep.errf("tool_gate.trip.denials", "must be 2 or more (got %d)", t.Denials)
	}
	if d, err := time.ParseDuration(strings.TrimSpace(t.Within)); err != nil || d <= 0 {
		rep.errf("tool_gate.trip.within", "must be a positive duration like 10m (got %q)", t.Within)
	}
	switch strings.ToLower(strings.TrimSpace(t.Scope)) {
	case "", "agent", "gate":
	default:
		rep.errf("tool_gate.trip.scope", "must be agent or gate (got %q)", t.Scope)
	}
}

// CheckToolGateShadow runs the tool_gate.shadow checks alone. The engine
// uses it on reload: a candidate with errors is refused and the shadow is
// switched off, while the live gate keeps running.
func CheckToolGateShadow(cfg *config.Config) []Finding {
	rep := &validateReport{}
	checkGateShadow(cfg, rep)
	out := make([]Finding, 0, len(rep.Findings))
	for _, f := range rep.Findings {
		out = append(out, Finding(f))
	}
	return out
}

// checkGateShadow validates tool_gate.shadow: the candidate file exists,
// parses and has a tool_gate section whose rules pass the same checks as the
// live ones. A candidate identical to the live rules can never differ.
func checkGateShadow(cfg *config.Config, rep *validateReport) {
	s := cfg.ToolGate.Shadow
	if s == nil {
		return
	}
	path := strings.TrimSpace(s.Config)
	if path == "" {
		rep.errf("tool_gate.shadow.config", "names the candidate config file; it is required")
		return
	}
	cand, err := config.LoadToolGateFile(path)
	if err != nil {
		rep.errf("tool_gate.shadow.config", "%v", err)
		return
	}
	// The candidate's rules, checked as a gate of their own; its callers,
	// trip and shadow play no part in the comparison.
	sub := &validateReport{}
	checkToolGate(&config.Config{Webhook: config.WebhookConfig{Enabled: true},
		ToolGate: config.ToolGateConfig{Enabled: true, Tools: cand.Tools}}, sub)
	for _, f := range sub.Findings {
		f.Path = "tool_gate.shadow: " + f.Path
		rep.Findings = append(rep.Findings, f)
	}
	if reflect.DeepEqual(cand.Tools, cfg.ToolGate.Tools) {
		rep.warnf("tool_gate.shadow.config", "%s has the same tool rules as the live gate — the shadow never records a difference", path)
	}
}

// checkGateCallers validates the named callers. A caller tool that is not in
// tool_gate.tools can never be allowed, and two callers sharing a token
// variable could not be told apart.
func checkGateCallers(gate config.ToolGateConfig, listed map[string]bool, rep *validateReport) {
	if gate.RequireCaller && len(gate.Callers) == 0 {
		rep.errf("tool_gate.require_caller", "no callers are configured — every gate request would be refused")
	}
	names, envs := map[string]bool{}, map[string]bool{}
	for i, c := range gate.Callers {
		p := fmt.Sprintf("tool_gate.callers[%d]", i)
		if strings.TrimSpace(c.Name) == "" {
			rep.errf(p+".name", "caller name is required")
		} else if names[c.Name] {
			rep.errf(p+".name", "duplicate caller %q", c.Name)
		}
		names[c.Name] = true
		switch {
		case strings.TrimSpace(c.TokenEnv) == "":
			rep.errf(p+".token_env", "names the env var holding the caller's token; it is required")
		case envs[c.TokenEnv]:
			rep.errf(p+".token_env", "%s is already another caller's token", c.TokenEnv)
		case os.Getenv(c.TokenEnv) == "":
			rep.warnf(p+".token_env", "env var %s is empty — this caller cannot authenticate", c.TokenEnv)
		}
		envs[c.TokenEnv] = true
		for j, tool := range c.Tools {
			if !listed[tool] {
				rep.warnf(fmt.Sprintf("%s.tools[%d]", p, j), "tool %q is not in tool_gate.tools, so the gate denies it anyway", tool)
			}
		}
	}
}

// checkArgConstraints validates one rule's `args:` block. A malformed regex or
// glob would otherwise fail every call at runtime (which is safe, but useless),
// and an empty constraint is almost always a typo'd condition key.
func checkArgConstraints(t config.ToolRule, p string, rep *validateReport) {
	for _, k := range slices.Sorted(maps.Keys(t.Args)) {
		c := t.Args[k]
		ap := fmt.Sprintf("%s.args.%s", p, k)
		if strings.TrimSpace(k) == "" {
			rep.errf(ap, "argument name is required")
		}
		if strings.HasPrefix(k, "#") {
			rep.errf(ap, "argument names starting with '#' are reserved for the gate's own counters")
		}
		if c.Empty() {
			rep.errf(ap, "no condition — use equals, one_of, glob, regex, min, max, review_above or max_per_day")
		}
		if c.Regex != "" {
			if _, err := regexp.Compile(c.Regex); err != nil {
				rep.errf(ap+".regex", "does not compile: %v", err)
			}
		}
		if c.Glob != "" {
			if err := config.CheckGlob(c.Glob); err != nil {
				rep.errf(ap+".glob", "%v", err)
			}
		}
		if c.Min != nil && c.Max != nil && *c.Min > *c.Max {
			rep.errf(ap, "min %v is greater than max %v", *c.Min, *c.Max)
		}
		if c.ReviewAbove != nil {
			if t.RequireApproval {
				rep.warnf(ap+".review_above", "tool %q already asks a human on every call, so review_above never changes a decision", t.Name)
			}
			if c.Max != nil && *c.ReviewAbove >= *c.Max {
				rep.errf(ap+".review_above", "review_above %v must be below max %v, or no value is ever reviewed", *c.ReviewAbove, *c.Max)
			}
		}
		if c.MaxPerDay != nil {
			if *c.MaxPerDay < 0 {
				rep.errf(ap+".max_per_day", "must not be negative (got %v)", *c.MaxPerDay)
			}
		}
	}
}

// checkApprovers validates a step's approver narrowing. The engine intersects
// step.approvers with the channel's allowed_users and never widens, so an id
// that is not an allowed user is dead weight that silently shrinks the real
// approver pool — worth an error while the operator is still looking at it,
// not a surprise at 4am when the gate cannot be satisfied.
func checkApprovers(cfg *config.Config, st config.StepConfig, spath string, rep *validateReport) {
	if len(st.Approvers) == 0 {
		return
	}
	allowed := map[int64]bool{}
	for _, id := range cfg.Telegram.Security.AllowedUsers {
		allowed[id] = true
	}
	seen := map[int64]bool{}
	valid := 0
	for _, id := range st.Approvers {
		if seen[id] {
			rep.warnf(spath+".approvers", "operator %d listed more than once (counted once)", id)
			continue
		}
		seen[id] = true
		if !allowed[id] {
			rep.errf(spath+".approvers", "operator %d is not in telegram.security.allowed_users — cannot approve anything", id)
			continue
		}
		valid++
	}
	need := st.Quorum
	if need < 1 {
		need = 1
	}
	if valid < need {
		rep.errf(spath+".approvers", "%d valid approver(s) cannot satisfy quorum %d — gate would hang until timeout", valid, need)
	}
}

func checkOrphanedSkills(cfg *config.Config, skills map[string]*skillsapi.SkillDef, rep *validateReport) {
	referenced := map[string]bool{}
	for _, p := range cfg.Pipelines {
		for _, st := range p.Steps {
			if st.Skill != "" {
				referenced[st.Skill] = true
			}
		}
	}
	for name := range skills {
		if !referenced[name] {
			rep.warnf("skills/"+name, "loaded but not referenced by any pipeline")
		}
	}
}

func checkSecretsHygiene(rep *validateReport) {
	if _, err := os.Stat("secrets.yaml"); err != nil {
		return
	}
	gi, err := os.ReadFile(".gitignore")
	if err != nil {
		rep.errf("secrets.yaml", "exists but no .gitignore found — risk of committing credentials")
		return
	}
	if !strings.Contains(string(gi), "secrets.yaml") {
		rep.errf("secrets.yaml", "exists but is not listed in .gitignore — risk of committing credentials")
	}
}

func printValidateReport(rep *validateReport, jsonOut, strict bool) int {
	errs := rep.errors()
	warns := len(rep.Findings) - errs

	if jsonOut {
		out := map[string]interface{}{
			"errors":   errs,
			"warnings": warns,
			"findings": rep.Findings,
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
	} else {
		for _, f := range rep.Findings {
			tag := "ERROR"
			if f.Level == "warn" {
				tag = "WARN "
			}
			fmt.Printf("%s %s: %s\n", tag, f.Path, f.Message)
		}
		if errs == 0 && warns == 0 {
			fmt.Println("OK")
		} else {
			fmt.Printf("\n%d error(s), %d warning(s)\n", errs, warns)
		}
	}

	if errs > 0 {
		return 1
	}
	if strict && warns > 0 {
		return 1
	}
	return 0
}

var definitionPinRE = regexp.MustCompile(config.DefinitionPinPattern)

var templateVarPattern = regexp.MustCompile(`\{\{\s*([a-zA-Z_][a-zA-Z0-9_]*)\s*\}\}`)

func extractTemplateVars(s string) []string {
	matches := templateVarPattern.FindAllStringSubmatch(s, -1)
	seen := map[string]bool{}
	var out []string
	for _, m := range matches {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

// isCommonDataKey marks data-map keys produced by deterministic actions in runPipeline.
// Used to suppress false-positive "missing template var" warnings.
func isCommonDataKey(k string) bool {
	switch k {
	case "input", "emails", "email_count", "contacts", "contact_count",
		"opportunities", "opportunity_count", "conversations", "conversation_count",
		"whatsapp_message", "whatsapp_from", "whatsapp_text",
		"voice_calls", "voice_call_count",
		"voice_handoffs", "voice_handoff_count",
		"voice_handoffs_resolved_count",
		"voice_learnings", "voice_learning_count",
		"voice_admin_commit_sha", "voice_admin_smoke_run_id", "voice_admin_publish_status",
		"workflow_id", "workflow_uuid",
		"http_response", "http_status", "http_response_body",
		"ai_output", "ai_raw", "approved":
		return true
	}
	return false
}

func knownActionNames() []string {
	var out []string
	for k := range validKnownActions {
		if k != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func knownApprovalChannels() []string { return channels.Names() }

func stepTypeNames() []string {
	return slices.Sorted(maps.Keys(validStepTypes))
}

// didYouMean returns ` — did you mean "ai"?` when got is a near miss for one of
// the candidates, or "" when nothing is close enough. A typo'd step type or
// action is the single most common config mistake, and "invalid type" plus a
// list of twelve valid names makes the reader do the diffing. Naming the likely
// intent turns that into a one-second fix.
//
// The cutoff is deliberately tight (edit distance <= 2, and never more than a
// third of the word): a wrong-but-not-similar value is a different mistake, and
// a confidently wrong suggestion is worse than none.
func didYouMean(got string, candidates []string) string {
	if got == "" {
		return ""
	}
	best, bestDist := "", 1<<30
	for _, c := range candidates {
		if c == "" {
			continue
		}
		d := editDistance(strings.ToLower(got), strings.ToLower(c))
		if d < bestDist {
			best, bestDist = c, d
		}
	}
	limit := len(got) / 3
	if limit > 2 {
		limit = 2
	}
	if limit < 1 {
		limit = 1
	}
	if best == "" || bestDist > limit {
		return ""
	}
	return fmt.Sprintf(" — did you mean %q?", best)
}

// editDistance is Damerau-Levenshtein (optimal string alignment), i.e.
// Levenshtein plus adjacent transposition as a single edit.
//
// Transposition has to count as one edit or the most common typo of all is
// missed: "ia" -> "ai" is two substitutions under plain Levenshtein, which
// pushes it past the cutoff on a short word and loses exactly the suggestion
// the config linter most wants to make.
func editDistance(a, b string) int {
	if a == b {
		return 0
	}
	ar, br := []rune(a), []rune(b)
	if len(ar) == 0 {
		return len(br)
	}
	if len(br) == 0 {
		return len(ar)
	}
	// Full matrix: the transposition rule needs row i-2.
	d := make([][]int, len(ar)+1)
	for i := range d {
		d[i] = make([]int, len(br)+1)
		d[i][0] = i
	}
	for j := 0; j <= len(br); j++ {
		d[0][j] = j
	}
	for i := 1; i <= len(ar); i++ {
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			d[i][j] = min3(d[i][j-1]+1, d[i-1][j]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && ar[i-1] == br[j-2] && ar[i-2] == br[j-1] {
				if t := d[i-2][j-2] + 1; t < d[i][j] {
					d[i][j] = t
				}
			}
		}
	}
	return d[len(ar)][len(br)]
}

func min3(a, b, c int) int {
	if b < a {
		a = b
	}
	if c < a {
		a = c
	}
	return a
}

// checkOutputSchema shares the runtime's flat schema contract. An unsupported
// definition must fail before a pipeline can accept unchecked model output.
func checkOutputSchema(schema map[string]interface{}, path string, rep *validateReport) {
	for _, finding := range outputschema.Check(schema) {
		rep.errf(path+".output_schema."+finding.Field, "%s", finding.Message)
	}
}

// checkOutputRetries bounds an ai step's output_retries. Each retry is a paid
// call, so the count is capped rather than left to the config.
func checkOutputRetries(st config.StepConfig, skills map[string]*skillsapi.SkillDef, path string, rep *validateReport) {
	if st.OutputRetries == nil {
		return
	}
	if n := *st.OutputRetries; n < 0 || n > config.MaxOutputRetries {
		rep.errf(path+".output_retries", "must be 0 to %d (got %d)", config.MaxOutputRetries, n)
		return
	}
	hasSchema := len(st.OutputSchema) > 0
	if sk, ok := skills[st.Skill]; ok && len(sk.OutputSchema) > 0 {
		hasSchema = true
	}
	if !hasSchema && *st.OutputRetries > 0 {
		rep.warnf(path+".output_retries", "has no effect: the step has no output_schema to validate against")
	}
}
