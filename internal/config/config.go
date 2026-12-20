// Package config holds the YAML-parsed configuration types shared by the engine
// (package main), the validator (internal/validate), and the test runner. The
// runtime-resolved secret fields (Telegram token, provider API key) are
// unexported and reached through accessors so callers in other packages can set
// and read them without widening the YAML surface.
package config

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"math/big"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/renezander030/draftcat/internal/outputschema"
	"github.com/renezander030/draftcat/internal/schedule"
	"github.com/renezander030/draftcat/internal/strictjson"
	"gopkg.in/yaml.v3"

	ghlapi "github.com/renezander030/draftcat/internal/ghl"
	gmailapi "github.com/renezander030/draftcat/internal/gmail"
)

type Config struct {
	Telegram    TelegramConfig         `yaml:"telegram"`
	Relay       RelayConfig            `yaml:"relay"`
	Gmail       gmailapi.GmailConfig   `yaml:"gmail"`
	GHL         ghlapi.GHLConfig       `yaml:"gohighlevel"`
	State       StateConfig            `yaml:"state"`
	Provider    ProviderConfig         `yaml:"provider"`
	Models      map[string]ModelConfig `yaml:"models"`
	Roles       map[string]string      `yaml:"roles"`
	Budgets     BudgetConfig           `yaml:"budgets"`
	Timeouts    TimeoutConfig          `yaml:"timeouts"`
	Policy      ApprovalPolicy         `yaml:"approval_policy"`
	ModelPolicy ModelPolicyConfig      `yaml:"model_policy"`
	ToolGate    ToolGateConfig         `yaml:"tool_gate"`
	Webhook     WebhookConfig          `yaml:"webhook"`
	Observ      ObservabilityConfig    `yaml:"observability"`
	Pipelines   []PipelineConfig       `yaml:"pipelines"`
	Receipts    ReceiptsConfig         `yaml:"receipts"`
	// Voice is parsed unconditionally as raw YAML. Decoded into voice.Config
	// only when draftcat is built with -tags voice. Lean builds ignore it.
	Voice yaml.Node `yaml:"voice"`
}

// StateConfig points at the SQLite file used for cross-run state (dedup +
// run history). Empty Path defaults to "./state.db".
type StateConfig struct {
	Path string `yaml:"path"`
}

// DefaultStatePath is the state store when neither DRAFTCAT_STATE_PATH nor
// state.path names one.
const DefaultStatePath = "./state.db"

// StatePath is where the engine and every subcommand find the state store:
// DRAFTCAT_STATE_PATH first (so a container can point state at a mounted disk
// without shadowing the baked config), then state.path, then ./state.db.
func (c *Config) StatePath() string {
	if v := strings.TrimSpace(os.Getenv("DRAFTCAT_STATE_PATH")); v != "" {
		return v
	}
	if c != nil && c.State.Path != "" {
		return c.State.Path
	}
	return DefaultStatePath
}

// ReceiptsConfig holds settings for the approval receipt history.
type ReceiptsConfig struct {
	// Anchor, when set, has the engine take an anchor of the whole receipt
	// history on a schedule and keep it outside the store. Absent = none.
	Anchor *ReceiptAnchorConfig `yaml:"anchor"`
}

// ReceiptAnchorConfig schedules the receipt anchor: Every is an interval
// ("24h"), or At is "HH:MM" (24-hour) once a day in Timezone, an IANA zone
// name (empty = the process's local zone). Exactly one of Every and At is
// set. File, when set, gets one JSON line per anchor; Notify sends the anchor
// to the operator channel.
type ReceiptAnchorConfig struct {
	Every    string `yaml:"every"`
	At       string `yaml:"at"`
	Timezone string `yaml:"timezone"`
	File     string `yaml:"file"`
	Notify   bool   `yaml:"notify"`
}

// MinReceiptAnchorEvery is the shortest interval receipts.anchor.every takes.
const MinReceiptAnchorEvery = time.Minute

// Schedule parses when the anchor is taken. It refuses neither or both of
// every and at, an interval under MinReceiptAnchorEvery, a time that is not
// HH:MM and an unknown zone.
func (a ReceiptAnchorConfig) Schedule() (schedule.Schedule, error) {
	every, at := strings.TrimSpace(a.Every), strings.TrimSpace(a.At)
	switch {
	case every == "" && at == "":
		return schedule.Schedule{}, fmt.Errorf("set every (an interval such as 24h) or at (HH:MM)")
	case every != "" && at != "":
		return schedule.Schedule{}, fmt.Errorf("set every or at, not both")
	case at != "":
		return schedule.ParseDaily(at, a.Timezone)
	}
	d, err := time.ParseDuration(every)
	if err != nil {
		return schedule.Schedule{}, fmt.Errorf("every %q is not a duration such as 24h", every)
	}
	if d < MinReceiptAnchorEvery {
		return schedule.Schedule{}, fmt.Errorf("every %s is shorter than the minimum %s", every, MinReceiptAnchorEvery)
	}
	return schedule.Parse(every, a.Timezone)
}

type TelegramConfig struct {
	TokenEnv string          `yaml:"token_env"`
	ChatID   int64           `yaml:"chat_id"`
	Security ChannelSecurity `yaml:"security"`
	// Digest, when set, sends the operator one message a day with what needs
	// a person. Absent = no digest. Not part of the tool gate's policy hash.
	Digest *DigestConfig `yaml:"digest" json:"-"`
	token  string
}

// DigestConfig is the daily operator digest: At is "HH:MM" (24-hour) in
// Timezone, an IANA zone name (empty = the process's local zone).
type DigestConfig struct {
	At       string `yaml:"at"`
	Timezone string `yaml:"timezone"`
}

// Default credential variables, read when the config names none (and as the
// fallback when the configured variable is empty). These are variable names,
// not credentials.
const (
	DefaultTelegramTokenEnv = "DRAFTCAT_TG_TOKEN"     // #nosec G101 -- env var name
	DefaultRelaySecretEnv   = "DRAFTCAT_RELAY_SECRET" // #nosec G101 -- env var name
	DefaultProviderKeyEnv   = "OPENROUTER_API_KEY"
)

// envNameOr is the configured variable name, or def when it is blank.
func envNameOr(configured, def string) string {
	if strings.TrimSpace(configured) != "" {
		return configured
	}
	return def
}

// TokenEnvName is the variable the bot token is read from, as operators see it.
func (t TelegramConfig) TokenEnvName() string { return envNameOr(t.TokenEnv, DefaultTelegramTokenEnv) }

// Token / SetToken access the runtime-resolved bot token (never parsed from YAML).
func (t TelegramConfig) Token() string      { return t.token }
func (t *TelegramConfig) SetToken(s string) { t.token = s }

// RelayConfig configures the `relay` operator channel: the hitl/v0 protocol
// endpoint that lets any external presenter (a Power Automate flow, a bot, n8n,
// a shell script) run the human round trip on draftcat's behalf.
//
// The relay exists so draftcat never owns a vendor's bot lifecycle. Teams is
// the motivating case — incoming webhooks were disabled in May 2026 and the
// only remaining in-binary path is an Azure app registration plus tenant admin
// consent, per vendor. See docs/hitl-protocol.md.
//
// The relay is untrusted: it can DENY (never answer, and the gate times out and
// the action does not fire) but it cannot AUTHORISE. Five checks enforce that —
// body-bound HMAC, clock-skew window, single-use nonce, payload-hash echo, and
// approver membership against Operators below.
type RelayConfig struct {
	// URL is the relay's dispatch endpoint. Empty = channel disabled.
	URL string `yaml:"url"`
	// SecretEnv names the env var holding the shared HMAC secret used in BOTH
	// directions. REQUIRED when URL is set.
	SecretEnv string `yaml:"secret_env"`
	// CallbackAddr is where the gate listens for decision envelopes, e.g.
	// "127.0.0.1:8089". Default "127.0.0.1:8089".
	CallbackAddr string `yaml:"callback_addr"`
	// PublicURL is the externally reachable base the relay posts decisions
	// back to; the callback path is appended. REQUIRED when URL is set,
	// because the relay cannot reach a loopback address.
	PublicURL string `yaml:"public_url"`
	// Operators maps each permitted human to the internal numeric ID the rest
	// of the engine already uses for quorum counting and approver scoping.
	// Identity is what travels on the wire and what the relay reports back.
	Operators []RelayOperator `yaml:"operators"`
	// Security carries the same allowed-user and input limits every operator
	// channel must declare. AllowedUsers holds the numeric IDs from Operators.
	Security ChannelSecurity `yaml:"security"`

	secret string
}

// RelayOperator binds a wire identity to the numeric operator ID used
// internally. Two representations exist because quorum, approver scoping and
// the audit trail were all built on int64 operator IDs, while a relay speaks in
// whatever identity its surface uses (an email, an SSO subject).
type RelayOperator struct {
	ID       int64  `yaml:"id"`
	Identity string `yaml:"identity"`
}

// Secret / SetSecret access the runtime-resolved relay secret (never parsed
// from YAML), matching how the Telegram bot token is handled.
func (r RelayConfig) Secret() string      { return r.secret }
func (r *RelayConfig) SetSecret(s string) { r.secret = s }

// SecretEnvName is the variable the relay secret is read from.
func (r RelayConfig) SecretEnvName() string { return envNameOr(r.SecretEnv, DefaultRelaySecretEnv) }

// Enabled reports whether the relay channel is configured at all.
func (r RelayConfig) Enabled() bool { return strings.TrimSpace(r.URL) != "" }

// IdentityFor returns the wire identity for a numeric operator ID.
func (r RelayConfig) IdentityFor(id int64) string {
	for _, op := range r.Operators {
		if op.ID == id {
			return op.Identity
		}
	}
	return ""
}

// OperatorFor returns the numeric operator ID for a wire identity, and whether
// it is known. An unknown identity is never admitted.
func (r RelayConfig) OperatorFor(identity string) (int64, bool) {
	for _, op := range r.Operators {
		if op.Identity == identity {
			return op.ID, true
		}
	}
	return 0, false
}

// ChannelSecurity is REQUIRED per operator channel. Engine refuses to start without it.
type ChannelSecurity struct {
	AllowedUsers   []int64 `yaml:"allowed_users"`    // TG user IDs / Slack user IDs that may interact
	MaxInputLength int     `yaml:"max_input_length"` // max chars per operator message (default 500)
	RateLimit      int     `yaml:"rate_limit"`       // max messages per minute per user (default 10)
	StripMarkdown  bool    `yaml:"strip_markdown"`   // strip formatting that could break prompt boundaries
}

type ProviderConfig struct {
	Type      string `yaml:"type"`
	APIKeyEnv string `yaml:"api_key_env"`
	BaseURL   string `yaml:"base_url"`
	// UsageAccounting asks the provider to report what each call actually cost
	// (OpenRouter: `usage.include`) and enforces the cost caps on that number,
	// falling back to the configured per-1k rates when the response carries no
	// cost. Rates alone undercount whenever a model bills reasoning tokens or
	// discounts cached ones. Omitted = on for OpenRouter, off for any other
	// OpenAI-compatible endpoint (those reject unknown request fields).
	UsageAccounting *bool `yaml:"usage_accounting"`
	// MaxRetries bounds how many times one call is retried on a transient
	// rate-limit rejection (429 without declared usage). 0 = default (3).
	MaxRetries int `yaml:"max_retries"`
	apiKey     string
}

// APIKey / SetAPIKey access the runtime-resolved provider key (never parsed from YAML).
func (p ProviderConfig) APIKey() string      { return p.apiKey }
func (p *ProviderConfig) SetAPIKey(s string) { p.apiKey = s }

// APIKeyEnvName is the variable the provider key is read from.
func (p ProviderConfig) APIKeyEnvName() string { return envNameOr(p.APIKeyEnv, DefaultProviderKeyEnv) }

// IsOpenRouter reports whether the provider is OpenRouter. An empty type has
// always meant OpenRouter (the key falls back to OPENROUTER_API_KEY).
func (p ProviderConfig) IsOpenRouter() bool {
	t := strings.ToLower(strings.TrimSpace(p.Type))
	return t == "" || t == "openrouter"
}

// UsageAccountingOn resolves the tri-state: explicit setting wins, otherwise
// on exactly when the provider is OpenRouter.
func (p ProviderConfig) UsageAccountingOn() bool {
	if p.UsageAccounting != nil {
		return *p.UsageAccounting
	}
	return p.IsOpenRouter()
}

// RetriesOrDefault returns the retry budget for one LLM call.
func (p ProviderConfig) RetriesOrDefault() int {
	if p.MaxRetries > 0 {
		return p.MaxRetries
	}
	return 3
}

type ModelConfig struct {
	Model     string  `yaml:"model"`
	MaxTokens int     `yaml:"max_tokens"`
	CostIn    float64 `yaml:"cost_per_1k_input"`
	CostOut   float64 `yaml:"cost_per_1k_output"`
	// PromptCache marks the part of an AI step's prompt that is the same on
	// every run (the prompt up to its first {{placeholder}}) for Anthropic
	// prompt caching. A call that starts with the same instructions within
	// five minutes reads them at a tenth of the input price; the call that
	// writes them pays 1.25x. Off by default: a step that runs less often than
	// that only pays the write. Applies to anthropic/ models on OpenRouter;
	// any other model or provider is sent the plain prompt as before.
	PromptCache bool `yaml:"prompt_cache"`
	// Free marks a model that costs nothing per call (a local model, a free
	// tier). Its calls are admitted after a cost cap is reached, so free work
	// keeps running when the paid budget is spent; token caps still apply and
	// any cost the provider reports still counts. A free model carries no
	// per-1k price.
	Free bool `yaml:"free"`
}

// IsAnthropic reports whether the model id names an Anthropic model on
// OpenRouter: "anthropic/claude-…", or a "~anthropic/…" latest alias.
func (m ModelConfig) IsAnthropic() bool {
	id := strings.ToLower(strings.TrimSpace(m.Model))
	return strings.HasPrefix(strings.TrimPrefix(id, "~"), "anthropic/")
}

// CachesPrompt reports whether calls to the model carry a prompt cache
// marker: prompt_cache is on, the model is Anthropic's and the provider is
// OpenRouter. Other OpenAI-compatible servers reject unknown request fields.
func (p ProviderConfig) CachesPrompt(m ModelConfig) bool {
	return m.PromptCache && m.IsAnthropic() && p.IsOpenRouter()
}

// Priced reports whether the model carries a per-1k price.
func (m ModelConfig) Priced() bool { return m.CostIn > 0 || m.CostOut > 0 }

// WorstCaseCost is the most one call can cost: an input bound of one token per
// three prompt bytes (rounded up) plus a full max_tokens completion, at the
// model's per-1k prices. 0 when the model has no prices.
func (m ModelConfig) WorstCaseCost(promptBytes, maxTokens int) float64 {
	if !m.Priced() || promptBytes < 0 || maxTokens < 0 {
		return 0
	}
	in := (promptBytes + 2) / 3
	return (float64(in)*m.CostIn + float64(maxTokens)*m.CostOut) / 1000
}

// ModelPolicyConfig applies deterministic checks immediately before model
// input is sent and immediately after model output is received.
type ModelPolicyConfig struct {
	Rules           []ModelPolicyRule `yaml:"rules"`
	MaxPreviewChars int               `yaml:"max_preview_chars"`
}

// ModelPolicyRule is an ordered regex rule. Action is deny or review.
type ModelPolicyRule struct {
	ID      string   `yaml:"id"`
	Phase   string   `yaml:"phase"` // input | output | both
	Roles   []string `yaml:"roles"`
	Pattern string   `yaml:"pattern"`
	Action  string   `yaml:"action"` // deny | review
	Reason  string   `yaml:"reason"`
}

func (p ModelPolicyConfig) PreviewLimit() int {
	if p.MaxPreviewChars > 0 {
		return p.MaxPreviewChars
	}
	return 800
}

// Match returns the first applicable rule, keeping evaluation deterministic.
func (p ModelPolicyConfig) Match(role, phase, text string) (*ModelPolicyRule, error) {
	for i := range p.Rules {
		r := &p.Rules[i]
		rPhase := strings.ToLower(strings.TrimSpace(r.Phase))
		if rPhase != "both" && rPhase != phase {
			continue
		}
		if len(r.Roles) > 0 {
			matchedRole := false
			for _, candidate := range r.Roles {
				if candidate == role {
					matchedRole = true
					break
				}
			}
			if !matchedRole {
				continue
			}
		}
		re, err := regexp.Compile(r.Pattern)
		if err != nil {
			return nil, fmt.Errorf("model policy rule %q: %w", r.ID, err)
		}
		if re.MatchString(text) {
			return r, nil
		}
	}
	return nil, nil
}

type BudgetConfig struct {
	PerStepTokens     int `yaml:"per_step_tokens"`
	PerPipelineTokens int `yaml:"per_pipeline_tokens"`
	PerDayTokens      int `yaml:"per_day_tokens"`
	PerDayCalls       int `yaml:"per_day_calls"`
	PerDayCallMinutes int `yaml:"per_day_call_minutes"`
	// PerDayCost / PerPipelineCost cap spend in MONEY rather than tokens, using
	// the same unit as models.<role>.cost_per_1k_input/output (draftcat does not
	// assume a currency — put your provider's rates in and the cap matches them).
	// Token caps answer "how much did it think"; these answer the question an
	// owner actually asks, "what will this cost me today". 0 = no cap, so
	// existing configs are unaffected.
	//
	// Enforcement is BETWEEN calls: a call is refused once spend has already
	// reached the cap, so a single in-flight call can overshoot by at most one
	// step. Pair with per_step_tokens to bound that overshoot.
	PerDayCost      float64 `yaml:"per_day_cost"`
	PerPipelineCost float64 `yaml:"per_pipeline_cost"`
	// ReserveMaxCost makes per_day_cost a ceiling on worst-case spend: a call
	// is admitted only if settled spend, the reservations of pending calls and
	// this call's maximum cost (see ModelConfig.WorstCaseCost) stay within the
	// cap. A model without prices reserves nothing. Default false.
	ReserveMaxCost bool `yaml:"reserve_max_cost"`
	// AlertAt lists fractions of the daily caps (per_day_tokens, per_day_cost,
	// and each pipeline's budget caps) at which the operator channel is
	// notified, e.g. [0.5, 0.8, 0.95]. Each threshold notifies once per UTC day
	// and cap, also across restarts.
	// Empty = no early warnings.
	AlertAt []float64 `yaml:"alert_at"`
}

type TimeoutConfig struct {
	AICall           string `yaml:"ai_call"`
	OperatorApproval string `yaml:"operator_approval"`
	PipelineTotal    string `yaml:"pipeline_total"`
	// ShutdownGrace is how long SIGINT/SIGTERM waits for running pipelines to
	// finish before the engine exits. New runs are refused during the wait.
	// Default 30s; "0s" exits at once.
	ShutdownGrace string `yaml:"shutdown_grace"`
}

// DefaultOperatorApproval is how long an approval gate waits for a human when
// timeouts.operator_approval does not say.
const DefaultOperatorApproval = 4 * time.Hour

// DefaultPipelineTotal is how long one pipeline run may take, approval waits
// included, when timeouts.pipeline_total does not say.
const DefaultPipelineTotal = 5 * time.Minute

// PipelineTotalWindow parses pipeline_total; empty, unparsable or zero =
// DefaultPipelineTotal.
func (t TimeoutConfig) PipelineTotalWindow() time.Duration {
	d, _ := time.ParseDuration(t.PipelineTotal)
	if d == 0 {
		return DefaultPipelineTotal
	}
	return d
}

// OperatorApprovalWindow parses operator_approval; empty, unparsable, zero or
// negative = DefaultOperatorApproval.
func (t TimeoutConfig) OperatorApprovalWindow() time.Duration {
	d, _ := time.ParseDuration(t.OperatorApproval)
	if d <= 0 {
		return DefaultOperatorApproval
	}
	return d
}

// WebhookConfig enables the opt-in HTTP trigger server. A pipeline with
// `schedule: webhook` runs only when an authenticated POST hits
// /hooks/<pipeline>. Default (disabled) opens no port — lean behavior is
// unchanged. The webhook only TRIGGERS a pipeline; the pipeline still runs its
// own approval gates, so the deterministic boundary is preserved.
type WebhookConfig struct {
	Enabled bool `yaml:"enabled"`
	// Addr is the listen address, e.g. "127.0.0.1:8088". Default "127.0.0.1:8088".
	Addr string `yaml:"addr"`
	// SecretEnv names the env var holding the bearer token required on every
	// request (Authorization: Bearer <token>). REQUIRED when enabled.
	SecretEnv string `yaml:"secret_env"`
	// MaxBodyBytes caps the request body read into data["webhook_body"].
	// Default 65536.
	MaxBodyBytes int64 `yaml:"max_body_bytes"`
	// RequireSignature demands a body-bound HMAC signature header on every
	// request, on top of the bearer token:
	//
	//     X-Draftcat-Signature: t=<unix>,v1=<hex hmac-sha256(t + "." + body)>
	//
	// A bearer token alone proves only that the caller once saw the token — a
	// captured header replays forever and the body is not bound to it, so an
	// intercepted request can be re-fired, or its body swapped, to start a
	// pipeline. The signature binds caller, body and time, which is the
	// Stripe/GitHub webhook norm.
	//
	// Default false keeps existing deployments working. Note that a signature
	// header, once present, is ALWAYS verified even when this is false — a
	// signer that breaks should fail loudly rather than be silently ignored.
	RequireSignature bool `yaml:"require_signature"`
	// MaxSkewSeconds bounds how far the signed timestamp may be from now, in
	// either direction. Default 300 (5 minutes).
	MaxSkewSeconds int64 `yaml:"max_skew_seconds"`
	secret         string
}

// Secret / SetSecret access the runtime-resolved webhook token (never parsed from YAML).
func (w WebhookConfig) Secret() string      { return w.secret }
func (w *WebhookConfig) SetSecret(s string) { w.secret = s }

// ObservabilityConfig toggles structured span emission (see internal/obs) and
// the opt-in exporters. Off by default. The DRAFTCAT_TRACE env var also enables
// span emission. The Prometheus/OTLP exporters are independent of Spans: either
// can be on while JSON span emission stays off.
type ObservabilityConfig struct {
	Spans      bool             `yaml:"spans"`
	Prometheus PrometheusConfig `yaml:"prometheus"`
	OTLP       OTLPConfig       `yaml:"otlp"`
}

// PrometheusConfig serves a /metrics endpoint when Enabled. Pull-based; opens
// one local port. Default disabled = no port opened (matches webhook ergonomics).
type PrometheusConfig struct {
	Enabled bool   `yaml:"enabled"`
	Addr    string `yaml:"addr"` // default "127.0.0.1:9090"
	Path    string `yaml:"path"` // default "/metrics"
}

// OTLPConfig pushes spans to an OTLP/HTTP collector. Default disabled.
type OTLPConfig struct {
	Enabled  bool   `yaml:"enabled"`
	Endpoint string `yaml:"endpoint"` // e.g. "http://127.0.0.1:4318/v1/traces"
	// HeaderEnv names an env var holding "key=value,key2=value2" headers
	// (e.g. an auth token). Never put secrets in YAML.
	HeaderEnv string `yaml:"header_env"`
}

type PipelineConfig struct {
	Name string `yaml:"name"`
	// Schedule is "manual", "webhook", an interval ("30m", "24h") or a
	// calendar schedule: a five-field cron expression ("0 8 * * 1-5") or
	// @hourly/@daily/@weekly/@monthly. See internal/schedule.
	Schedule string `yaml:"schedule"`
	// Timezone is the IANA zone calendar schedules run in ("Europe/Berlin").
	// Empty = the process's local zone. Ignored for intervals.
	Timezone string `yaml:"timezone"`
	// CatchUp runs a calendar slot that passed while the engine was down once
	// at startup. Intervals always continue from the last recorded run.
	CatchUp bool `yaml:"catch_up"`
	// PauseAfterFailures pauses a timer-scheduled pipeline after this many
	// consecutive failed runs and tells the operator once. 0 = never pause.
	// /cron resume clears the count.
	PauseAfterFailures int `yaml:"pause_after_failures"`
	// Budget caps this pipeline's own share of the UTC day, on top of the
	// global budgets. Zero or absent = no pipeline cap.
	Budget PipelineBudgetConfig `yaml:"budget"`
	// InputSchema checks the request body of a webhook pipeline before a run
	// is admitted: the body must be one JSON object meeting the same flat
	// field schema as a step's output_schema. Empty = the body is not checked.
	InputSchema outputschema.Schema `yaml:"input_schema"`
	Steps       []StepConfig        `yaml:"steps"`
}

// PipelineBudgetConfig is one pipeline's daily allowance of model usage. It is
// counted from the model calls attributed to the pipeline on the current UTC
// date and enforced at the same admission gate as budgets.per_day_tokens and
// budgets.per_day_cost, with the same semantics: a token cap refuses a call
// whose requested completion would cross it, a cost cap refuses calls once
// settled spend has reached it. 0 = no cap.
type PipelineBudgetConfig struct {
	PerDayTokens int     `yaml:"per_day_tokens"`
	PerDayCost   float64 `yaml:"per_day_cost"`
	// ReserveMaxCost applies the worst-case reservation of
	// budgets.reserve_max_cost to this pipeline's per_day_cost.
	ReserveMaxCost bool `yaml:"reserve_max_cost"`
}

// Capped reports whether either daily cap is set.
func (b PipelineBudgetConfig) Capped() bool { return b.PerDayTokens > 0 || b.PerDayCost > 0 }

// PipelineCap is one named pipeline's daily budget.
type PipelineCap struct {
	Name   string
	Budget PipelineBudgetConfig
}

// CappedPipelines lists the named pipelines that set a daily budget, in config
// order.
func (c *Config) CappedPipelines() []PipelineCap {
	if c == nil {
		return nil
	}
	var out []PipelineCap
	for _, p := range c.Pipelines {
		if p.Name != "" && p.Budget.Capped() {
			out = append(out, PipelineCap{Name: p.Name, Budget: p.Budget})
		}
	}
	return out
}

// Pipeline returns the first pipeline with this name, and whether there is one.
func (c *Config) Pipeline(name string) (PipelineConfig, bool) {
	if c == nil {
		return PipelineConfig{}, false
	}
	for _, p := range c.Pipelines {
		if p.Name == name {
			return p, true
		}
	}
	return PipelineConfig{}, false
}

// PipelineBudget returns the daily caps of the named pipeline, zero when the
// pipeline is unknown or uncapped.
func (c *Config) PipelineBudget(name string) PipelineBudgetConfig {
	if name == "" {
		return PipelineBudgetConfig{}
	}
	p, _ := c.Pipeline(name)
	return p.Budget
}

type StepConfig struct {
	Name         string              `yaml:"name"`
	Type         string              `yaml:"type"`   // deterministic, ai, approval
	Action       string              `yaml:"action"` // deterministic action name
	Role         string              `yaml:"role"`
	Skill        string              `yaml:"skill"` // reference to skills/<name>.yaml
	Prompt       string              `yaml:"prompt"`
	Vars         map[string]string   `yaml:"vars"` // variables injected into skill prompt
	Mode         string              `yaml:"mode"`
	Channel      string              `yaml:"channel"`
	OutputSchema outputschema.Schema `yaml:"output_schema"`
	// OutputRetries is how many more times an ai step asks the model when a
	// reply fails its output_schema. Each retry repeats the prompt with the
	// validation error appended and is a call of its own: model policy and
	// budget admission apply to it as to the first. Omitted = 1, 0 = fail on
	// the first invalid reply, at most MaxOutputRetries.
	OutputRetries *int `yaml:"output_retries"`
	// Quorum is the number of distinct human operators that must approve this
	// approval step before the action is released. 0 or 1 = single approver
	// (default, unchanged behavior). Only the telegram channel implements N>=2.
	Quorum int `yaml:"quorum"`
	// Approvers narrows WHO may decide this step to a subset of the channel's
	// allowed_users. Empty = anyone on allowed_users, i.e. today's behavior.
	//
	// allowed_users is one flat list and quorum is only a count, so until now
	// every operator could approve every action: the assistant who triages
	// inbox drafts could also release an invoice. This is the missing axis —
	// quorum says how many, approvers says which ones.
	//
	// A quorum step needs at least Quorum entries here or it can never be
	// satisfied; the validator enforces that rather than letting it hang until
	// the approval timeout.
	Approvers []int64 `yaml:"approvers"`
	// Risk is the operator's own classification of what this step releases:
	// "low", "normal" (default) or "high". It is declared in config, never
	// inferred by a model. It travels on the hitl/v0 envelope so a relay can
	// style the prompt, and it is the axis approval_policy matches on.
	//
	// "high" can never be auto-approved, whatever the policy says.
	Risk string `yaml:"risk"`
	// EscalateAfter re-notifies the operator channel once this much of the
	// approval window has passed with no decision, e.g. "30m". Empty = no
	// reminder, today's behavior.
	EscalateAfter string `yaml:"escalate_after"`
	// EscalateTo names additional operators to notify at the reminder. They are
	// NOT added to the permitted approver set — escalation widens who is TOLD,
	// never who may decide, because widening authority on a timer would let a
	// slow operator silently promote someone the config never approved.
	EscalateTo []int64 `yaml:"escalate_to"`
}

// Output retry bounds for an ai step's output_schema.
const (
	DefaultOutputRetries = 1
	MaxOutputRetries     = 3
)

// OutputRetriesOrDefault returns the step's output retry count, clamped to
// 0..MaxOutputRetries so a config that skipped validation stays bounded.
func (s StepConfig) OutputRetriesOrDefault() int {
	if s.OutputRetries == nil {
		return DefaultOutputRetries
	}
	return min(max(*s.OutputRetries, 0), MaxOutputRetries)
}

// Risk levels. Declared by the operator in config, never inferred.
const (
	RiskLow    = "low"
	RiskNormal = "normal"
	RiskHigh   = "high"
)

// RiskOf returns the step's declared risk, defaulting to normal.
func (s StepConfig) RiskOf() string {
	switch strings.ToLower(strings.TrimSpace(s.Risk)) {
	case RiskLow:
		return RiskLow
	case RiskHigh:
		return RiskHigh
	default:
		return RiskNormal
	}
}

// ApprovalPolicy lets an operator decide IN ADVANCE that a declared class of
// action does not need a fresh tap every time.
//
// The reason this exists is that an approval gate people switch off protects
// nothing. Operators facing a prompt for every low-risk action reliably disable
// the gate wholesale, which trades a narrow, audited exemption for a total one.
// A policy tier is still an explicit operator decision — made once, in version
// control, reviewable — and every auto-approval is written to the audit trail
// with decision "policy_approve" and the rule that fired, so the trail always
// distinguishes what a human tapped from what a policy released.
//
// Empty policy = nothing is ever auto-approved, which is the default.
type ApprovalPolicy struct {
	AutoApprove []AutoApproveRule `yaml:"auto_approve"`
}

// AutoApproveRule matches an approval step. Every non-empty field must match;
// an empty field is a wildcard. A rule with no Risk is rejected by the
// validator — an unscoped auto-approve is how a policy tier turns into "no gate
// at all" by accident.
type AutoApproveRule struct {
	Risk     string `yaml:"risk"`
	Pipeline string `yaml:"pipeline"`
	Step     string `yaml:"step"`
	// MaxCost, when > 0, refuses the exemption once the pipeline has already
	// spent that much, so a cheap-per-action rule cannot quietly cover an
	// expensive run.
	MaxCost float64 `yaml:"max_cost"`
	// Reason is the operator's note for the audit trail, e.g. "internal drafts
	// only". Recorded on every row the rule releases.
	Reason string `yaml:"reason"`
}

// Match reports whether the rule covers this step, and is the single place the
// exemption is decided. High-risk steps are excluded here rather than at the
// call site so no future caller can route around it.
func (r AutoApproveRule) Match(pipeline string, st StepConfig, pipelineCost float64) bool {
	if st.RiskOf() == RiskHigh {
		return false
	}
	if r.Risk == "" || !strings.EqualFold(r.Risk, st.RiskOf()) {
		return false
	}
	if r.Pipeline != "" && r.Pipeline != pipeline {
		return false
	}
	if r.Step != "" && r.Step != st.Name {
		return false
	}
	if r.MaxCost > 0 && pipelineCost >= r.MaxCost {
		return false
	}
	return true
}

// AutoApproves returns the first matching rule, or nil when the step needs a
// human.
func (p ApprovalPolicy) AutoApproves(pipeline string, st StepConfig, pipelineCost float64) *AutoApproveRule {
	for i := range p.AutoApprove {
		if p.AutoApprove[i].Match(pipeline, st, pipelineCost) {
			return &p.AutoApprove[i]
		}
	}
	return nil
}

// ToolGateConfig exposes the approval gate to an agent's individual tool calls,
// not just to declared pipeline steps.
//
// draftcat's claim is to be the gate an agent cannot route around. For a
// pipeline that is structurally true. For a harness that also calls MCP or SDK
// tools mid-run it was true only by convention: those calls never reached the
// gate. This endpoint closes that by letting the harness ask permission for one
// tool call and get a decision back, with the same policy, audit and human
// escalation the pipeline steps use.
//
// Default is deny: a tool nobody listed is refused, so forgetting to configure
// a tool fails closed.
type ToolGateConfig struct {
	Enabled bool `yaml:"enabled"`
	// Tools is the allowlist. A name not listed here is denied.
	Tools []ToolRule `yaml:"tools"`
	// NotifyDenials tells the operator channel about calls the gate refused
	// WITHOUT asking a human — an unlisted tool, an argument that failed a
	// rule with on_mismatch: deny, the repeat guard. A human's own Skip is not
	// repeated back. Notices are deduplicated per agent+tool+reason inside
	// notify_window. Omitted = on.
	NotifyDenials *bool `yaml:"notify_denials"`
	// NotifyWindow is the dedup window for denial notices. Default 10m.
	NotifyWindow string `yaml:"notify_window"`
	// RepeatWindow is how long the gate remembers its decision on an identical
	// call (same agent, tool and argument hash). Inside it a call the operator
	// or a rule already denied is denied again without a new prompt, and a rule
	// with remember_approval reuses an approval. "0" disables. Default 10m.
	RepeatWindow string `yaml:"repeat_window"`
	// MaxRepeats caps how many times the identical call may reach the human
	// inside repeat_window before the gate stops asking and denies. 0 = no cap.
	MaxRepeats int `yaml:"max_repeats"`
	// NotifyOutcomes tells the operator channel when a harness reports what
	// an allowed action did: "off" (default), "failed", or "all".
	NotifyOutcomes string `yaml:"notify_outcomes"`
	// Callers gives each agent harness its own bearer token. A request that
	// presents one is made as that caller: the token fixes its agent name, it
	// may call only the tools it lists, and it reaches only its own actions.
	// The webhook token keeps working for every tool unless RequireCaller.
	Callers []GateCaller `yaml:"callers"`
	// RequireCaller refuses the webhook token on the gate, so every call is
	// made under a caller's own token.
	RequireCaller bool `yaml:"require_caller"`
	// ExecutionGrant adds a signed grant to every successful consume, which
	// the tool checks before it acts.
	ExecutionGrant ExecutionGrantConfig `yaml:"execution_grant"`
	// Trip freezes an agent, or the whole gate, once the gate has refused
	// that agent's calls Denials times within Within. Omitted = never.
	Trip *GateTrip `yaml:"trip"`
	// Shadow decides every live call a second time under a candidate config's
	// tool_gate and records the calls the two decide differently. It never
	// changes a live decision. Omitted = off.
	Shadow *GateShadow `yaml:"shadow"`
}

// GateShadow is tool_gate.shadow.
type GateShadow struct {
	// Config is the candidate config file; its tool_gate section is the
	// policy under test. It is re-read on reload.
	Config string `yaml:"config"`
}

// LoadToolGateFile reads the tool_gate section of a config file, the way
// tool_gate.shadow names one. A file without the section is an error.
func LoadToolGateFile(path string) (ToolGateConfig, error) {
	// #nosec G304 -- the operator's own candidate config.
	raw, err := os.ReadFile(path)
	if err != nil {
		return ToolGateConfig{}, fmt.Errorf("read %s: %w", path, err)
	}
	var file struct {
		ToolGate *ToolGateConfig `yaml:"tool_gate"`
	}
	if err := yaml.Unmarshal(raw, &file); err != nil {
		return ToolGateConfig{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if file.ToolGate == nil {
		return ToolGateConfig{}, fmt.Errorf("%s has no tool_gate section", path)
	}
	return *file.ToolGate, nil
}

// GateTrip is tool_gate.trip: the freeze an agent earns by being refused
// again and again.
type GateTrip struct {
	// Denials is how many counted denials of one agent's calls trip it.
	Denials int `yaml:"denials"`
	// Within is the sliding window the denials have to fall in ("10m").
	Within string `yaml:"within"`
	// Scope is agent (default: freeze that agent only) or gate (freeze the
	// whole gate, like /freeze).
	Scope string `yaml:"scope"`
}

// WithinDuration parses within. Anything that is not a positive duration is
// 0, which never trips; validate refuses it.
func (t GateTrip) WithinDuration() time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(t.Within))
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// ScopeOrDefault normalizes scope: gate, or agent for anything else.
func (t GateTrip) ScopeOrDefault() string {
	if strings.EqualFold(strings.TrimSpace(t.Scope), "gate") {
		return "gate"
	}
	return "agent"
}

// ExecutionGrantConfig names the key execution grants are signed with. The
// tool that verifies a grant holds the same key.
type ExecutionGrantConfig struct {
	SecretEnv string `yaml:"secret_env"`
}

// Secret returns the signing key, or nil when execution grants are off.
func (e ExecutionGrantConfig) Secret() []byte {
	if strings.TrimSpace(e.SecretEnv) == "" {
		return nil
	}
	return []byte(os.Getenv(e.SecretEnv))
}

// GateCaller is one named harness allowed to use the tool-call gate.
type GateCaller struct {
	// Name is the agent name the gate records for this caller.
	Name string `yaml:"name"`
	// TokenEnv names the env var holding the caller's bearer token.
	TokenEnv string `yaml:"token_env"`
	// Tools limits the caller to these tool names. Empty = every listed tool.
	Tools []string `yaml:"tools"`
}

// Allows reports whether the caller may ask about this tool. The tool still
// has to be in tool_gate.tools.
func (c GateCaller) Allows(tool string) bool {
	if len(c.Tools) == 0 {
		return true
	}
	for _, t := range c.Tools {
		if t == tool {
			return true
		}
	}
	return false
}

// NotifyOutcomesMode normalizes notify_outcomes; empty or unknown is off.
func (g ToolGateConfig) NotifyOutcomesMode() string {
	switch m := strings.ToLower(strings.TrimSpace(g.NotifyOutcomes)); m {
	case "failed", "all":
		return m
	default:
		return "off"
	}
}

// NotifyDenialsOn resolves the tri-state; omitted means on.
func (g ToolGateConfig) NotifyDenialsOn() bool {
	if g.NotifyDenials != nil {
		return *g.NotifyDenials
	}
	return true
}

// NotifyWindowOrDefault parses notify_window; unparseable or empty = 10m.
func (g ToolGateConfig) NotifyWindowOrDefault() time.Duration {
	return durationOr(g.NotifyWindow, 10*time.Minute)
}

// RepeatWindowOrDefault parses repeat_window; empty = 10m, "0" = off.
func (g ToolGateConfig) RepeatWindowOrDefault() time.Duration {
	return durationOr(g.RepeatWindow, 10*time.Minute)
}

func durationOr(s string, def time.Duration) time.Duration {
	s = strings.TrimSpace(s)
	if s == "" {
		return def
	}
	if s == "0" {
		return 0
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return def
	}
	return d
}

// ToolRule declares how one named tool call is handled.
type ToolRule struct {
	Name string `yaml:"name"`
	// Risk classifies the tool the same way a step is classified.
	Risk string `yaml:"risk"`
	// RequireApproval sends the call to the operator channel before allowing
	// it. Without this, a listed tool is allowed on the strength of being
	// listed — which is a real, auditable decision the operator made in config.
	RequireApproval bool `yaml:"require_approval"`
	// Args constrains the call's arguments. Each key names a top-level
	// argument; the call matches the rule only when every constraint holds.
	// A listed key that is absent from the call is a mismatch unless the
	// constraint says `optional: true`. What happens on a mismatch is
	// OnMismatch — the rule never widens on a mismatch, only tightens.
	Args map[string]ArgConstraint `yaml:"args"`
	// OnMismatch is what the gate does when the arguments fail the
	// constraints: "approve" (default) asks a human even if the rule would
	// otherwise allow silently; "deny" refuses without asking.
	OnMismatch string `yaml:"on_mismatch"`
	// RememberApproval lets an identical call (same agent, tool, argument hash)
	// inside tool_gate.repeat_window reuse an operator's approval instead of
	// asking again. Off by default: approving one send does not approve the
	// next, because the next one has the same side effect.
	RememberApproval bool `yaml:"remember_approval"`
	// ApprovalWindow is how long a call of this tool waits for a human, and
	// how long its permit stays valid, in place of timeouts.operator_approval:
	// short for a low-risk tool, longer for a deploy ("2m", "8h"). Omitted =
	// operator_approval. Not part of the policy hash itself: the window it
	// yields is, like operator_approval.
	ApprovalWindow string `yaml:"approval_window" json:"-"`
	// MaxCallsPerDay caps how many calls of this tool the gate allows in one
	// UTC day. A call counts from the moment it is allowed, consumed or not,
	// like a max_per_day total; a call past the cap is handled like a mismatch
	// (on_mismatch). Omitted = no count cap.
	MaxCallsPerDay *int `yaml:"max_calls_per_day" json:",omitempty"`
	// AllowGrants lets an operator issue a standing grant for this tool: for a
	// set time and number of calls, a call the rule would ask about only
	// because it requires approval is released on the operator's earlier word.
	// Calls outside the arguments or past a daily total still go to a human.
	// Never on a high-risk tool.
	AllowGrants bool `yaml:"allow_grants" json:",omitempty"`
	// DefinitionSHA256 pins what the tool declares about itself: the sha256 of
	// the canonical JSON of the definition the harness sends with the call
	// (name, description, input schema, annotations). A call whose definition
	// is missing or hashes differently is handled like an argument mismatch
	// (on_mismatch). Omitted = the definition is not checked.
	DefinitionSHA256 string `yaml:"definition_sha256" json:",omitempty"`
	// DefinitionFile pins the definition to the one held in this file (a JSON
	// object, as `draftcat gate hash-definition` reads it) instead of to its
	// hash. The pin is the file's canonical hash, so a rule moved from
	// definition_sha256 to a file with the same content decides the same and
	// keeps its policy hash, and a call whose definition differs is told what
	// changed. Read at start and on every reload; a relative path is read from
	// the working directory, like state.path. Not part of the policy hash: the
	// pin it yields is.
	DefinitionFile string `yaml:"definition_file" json:"-"`
	// pinned holds what DefinitionFile read. Every copy of the rule shares it,
	// so a reload that re-reads the file reaches the running gate, whose rules
	// otherwise change only at restart.
	pinned *definitionSlot
}

// DefinitionPinPattern is the form of a definition_sha256 value.
const DefinitionPinPattern = `^sha256:[0-9a-f]{64}$`

// MaxToolDefinitionBytes bounds a definition_file. A definition reaches the
// gate inside a request body of at most 1 MiB, so a larger one could never
// match.
const MaxToolDefinitionBytes = 1 << 20

// PinnedDefinition is a tool definition read from a rule's definition_file
// and its canonical hash, the value definition_sha256 would hold for it.
type PinnedDefinition struct {
	Definition map[string]interface{}
	SHA256     string
}

type definitionSlot struct {
	cur atomic.Pointer[PinnedDefinition]
}

// Pinned returns the definition read from definition_file, or nil when the
// rule has none or it has not been read.
func (t ToolRule) Pinned() *PinnedDefinition {
	if t.pinned == nil {
		return nil
	}
	return t.pinned.cur.Load()
}

// SetPinned records what definition_file read. The first call gives the rule
// the slot its copies share, so it has to happen before the rule is shared
// (the engine makes it at start); a later call replaces the definition for
// every copy at once and is safe while the gate runs.
func (t *ToolRule) SetPinned(p *PinnedDefinition) {
	if t.pinned == nil {
		t.pinned = &definitionSlot{}
	}
	t.pinned.cur.Store(p)
}

// ParseToolDefinition decodes a tool definition: one non-empty JSON object,
// numbers kept as written, no duplicate keys or trailing content. A
// definition sent with a call is decoded the same way, so both hash alike.
func ParseToolDefinition(raw []byte) (map[string]interface{}, error) {
	var def map[string]interface{}
	if err := strictjson.Decode(raw, &def); err != nil {
		return nil, err
	}
	if len(def) == 0 {
		return nil, fmt.Errorf("empty object")
	}
	return def, nil
}

// ReadToolDefinition reads and decodes a rule's definition_file, refusing one
// larger than MaxToolDefinitionBytes.
func ReadToolDefinition(file string) (map[string]interface{}, error) {
	// #nosec G304 -- the operator's own definition_file.
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, MaxToolDefinitionBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	if len(raw) > MaxToolDefinitionBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", file, MaxToolDefinitionBytes)
	}
	def, err := ParseToolDefinition(raw)
	if err != nil {
		return nil, fmt.Errorf("%s is not a JSON object with a tool definition: %w", file, err)
	}
	return def, nil
}

// Grantable reports whether an operator may issue a standing grant for the
// tool: the rule allows grants and the tool is not high risk.
func (t ToolRule) Grantable() bool { return t.AllowGrants && t.RiskOf() != RiskHigh }

// CallCountKey is the running-total key the gate counts allowed calls under
// for max_calls_per_day. It cannot collide with an argument name: validate
// refuses argument names that start with '#'.
const CallCountKey = "#calls"

// ArgConstraint is one condition on one argument. Every non-empty field must
// hold. Values are compared in their string form (JSON number spelling is retained,
// booleans as true/false, anything structured as compact JSON) except min/max,
// which need a number.
type ArgConstraint struct {
	Equals   interface{} `yaml:"equals"`
	OneOf    []string    `yaml:"one_of"`
	Glob     string      `yaml:"glob"`  // path.Match syntax: * ? [...], plus ** segments (MatchGlob)
	Regex    string      `yaml:"regex"` // Go RE2, unanchored unless you write ^ $
	Max      *float64    `yaml:"max"`
	Min      *float64    `yaml:"min"`
	Optional bool        `yaml:"optional"`
	// ReviewAbove sends a call whose value is above it to a human, even when
	// the rule would otherwise allow it silently. Together with max it makes
	// three bands: allowed up to review_above, asked up to max, refused or
	// asked (on_mismatch) above max.
	ReviewAbove *float64 `yaml:"review_above" json:",omitempty"`
	// MaxPerDay caps the running total of this argument across the tool's
	// allowed calls in one UTC day. A call that would take the total past it
	// is handled like a mismatch (on_mismatch).
	MaxPerDay *float64 `yaml:"max_per_day" json:",omitempty"`
}

// Empty reports a constraint with no condition at all — almost certainly a
// typo'd key, and worth refusing at validate time.
func (c ArgConstraint) Empty() bool {
	return c.Equals == nil && len(c.OneOf) == 0 && c.Glob == "" && c.Regex == "" && c.Max == nil && c.Min == nil &&
		c.ReviewAbove == nil && c.MaxPerDay == nil
}

// numeric reports whether the constraint compares the value as a number.
func (c ArgConstraint) numeric() bool {
	return c.Max != nil || c.Min != nil || c.ReviewAbove != nil || c.MaxPerDay != nil
}

// Check returns whether v satisfies the constraint and, when it does not, a
// short reason naming the failing condition. present=false means the argument
// was not in the call at all.
func (c ArgConstraint) Check(v interface{}, present bool) (bool, string) {
	if !present {
		if c.Optional {
			return true, ""
		}
		return false, "missing"
	}
	s := ArgString(v)
	if c.Equals != nil && s != ArgString(c.Equals) {
		return false, fmt.Sprintf("%q is not %q", clip(s), clip(ArgString(c.Equals)))
	}
	if len(c.OneOf) > 0 {
		found := false
		for _, o := range c.OneOf {
			if s == o {
				found = true
				break
			}
		}
		if !found {
			return false, fmt.Sprintf("%q is not one of [%s]", clip(s), strings.Join(c.OneOf, ", "))
		}
	}
	if c.Glob != "" {
		ok, err := MatchGlob(c.Glob, s)
		if err == nil && !ok && hasParentSegment(s) {
			return false, fmt.Sprintf("%q has a .. segment, which a glob never matches", clip(s))
		}
		if err != nil || !ok {
			return false, fmt.Sprintf("%q does not match glob %q", clip(s), c.Glob)
		}
	}
	if c.Regex != "" {
		re, err := regexp.Compile(c.Regex)
		if err != nil || !re.MatchString(s) {
			return false, fmt.Sprintf("%q does not match regex %q", clip(s), c.Regex)
		}
	}
	if c.numeric() {
		f, ok := exactArgNumber(v)
		if !ok {
			return false, fmt.Sprintf("%q is not a number", clip(s))
		}
		if c.Max != nil && (math.IsNaN(*c.Max) || math.IsInf(*c.Max, 0) || f.Cmp(exactBound(*c.Max)) > 0) {
			return false, fmt.Sprintf("%s exceeds max %s", s, strconv.FormatFloat(*c.Max, 'f', -1, 64))
		}
		if c.Min != nil && (math.IsNaN(*c.Min) || math.IsInf(*c.Min, 0) || f.Cmp(exactBound(*c.Min)) < 0) {
			return false, fmt.Sprintf("%s is below min %s", s, strconv.FormatFloat(*c.Min, 'f', -1, 64))
		}
		if c.MaxPerDay != nil && f.Sign() < 0 {
			return false, fmt.Sprintf("%s is negative; max_per_day counts amounts of 0 or more", s)
		}
	}
	return true, ""
}

// Review reports whether a present numeric value is above review_above, with
// a one-line reason. A value that is not a number is Check's to refuse.
func (c ArgConstraint) Review(v interface{}, present bool) (bool, string) {
	if c.ReviewAbove == nil || !present {
		return false, ""
	}
	f, ok := exactArgNumber(v)
	if !ok || math.IsNaN(*c.ReviewAbove) || math.IsInf(*c.ReviewAbove, 0) || f.Cmp(exactBound(*c.ReviewAbove)) <= 0 {
		return false, ""
	}
	return true, fmt.Sprintf("%s is above review_above %s", ArgString(v), strconv.FormatFloat(*c.ReviewAbove, 'f', -1, 64))
}

// ArgString renders an argument value the way constraints compare it.
func ArgString(v interface{}) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case json.Number:
		return x.String()
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprintf("%v", v)
		}
		return string(b)
	}
}

func exactBound(v float64) *big.Rat {
	r, _ := new(big.Rat).SetString(strconv.FormatFloat(v, 'g', -1, 64))
	return r
}

func exactArgNumber(v interface{}) (*big.Rat, bool) {
	s := strings.TrimSpace(ArgString(v))
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exponent, err := strconv.Atoi(s[i+1:])
		if err != nil || exponent < -4096 || exponent > 4096 {
			return nil, false
		}
	}
	// Bound exponent work and reject NaN/Inf while retaining exact decimal digits.
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, false
	}
	return new(big.Rat).SetString(s)
}

func clip(s string) string {
	if len(s) > 80 {
		return s[:77] + "..."
	}
	return s
}

// MatchArgs checks the call's arguments against the rule. It returns true when
// the rule has no constraints or all of them hold; otherwise false and a
// one-line reason naming the first failing argument. Keys are checked in
// sorted order so the reason is stable.
func (t ToolRule) MatchArgs(args map[string]interface{}) (bool, string) {
	for _, k := range t.argKeys() {
		v, present := args[k]
		if ok, why := t.Args[k].Check(v, present); !ok {
			return false, k + ": " + why
		}
	}
	return true, ""
}

// ReviewArgs reports whether any argument is above its review_above, with the
// first such argument's reason. Keys are checked in sorted order.
func (t ToolRule) ReviewArgs(args map[string]interface{}) (bool, string) {
	for _, k := range t.argKeys() {
		v, present := args[k]
		if review, why := t.Args[k].Review(v, present); review {
			return true, k + ": " + why
		}
	}
	return false, ""
}

// CappedAmounts returns the exact value of each argument under max_per_day,
// for the running totals. A value that is not a number is left out; Check
// refuses it.
func (t ToolRule) CappedAmounts(args map[string]interface{}) map[string]string {
	amounts := map[string]string{}
	for _, k := range t.DailyCaps() {
		if n, ok := exactArgNumber(args[k]); ok {
			amounts[k] = n.RatString()
		}
	}
	if t.MaxCallsPerDay != nil {
		amounts[CallCountKey] = "1"
	}
	return amounts
}

// Capped reports whether the rule keeps a running daily total: an argument
// with max_per_day, or max_calls_per_day.
func (t ToolRule) Capped() bool {
	return t.MaxCallsPerDay != nil || len(t.DailyCaps()) > 0
}

// DailyCapReading is what max_per_day says about one call: a line per capped
// argument with today's total so far, and the first argument this call would
// take past its cap.
type DailyCapReading struct {
	Totals  []string
	OverArg string
	// Rule names the cap the call would pass: max_per_day.<arg> or
	// max_calls_per_day.
	Rule string
	Why  string
}

// ReadDailyCaps checks each capped argument the call carries against today's
// total, read through spent. A rule that refuses on a mismatch stops at the
// first cap the call would pass. A total that cannot be read is an error.
func (t ToolRule) ReadDailyCaps(args map[string]interface{}, spent func(arg string) (*big.Rat, error)) (DailyCapReading, error) {
	var r DailyCapReading
	for _, arg := range t.DailyCaps() {
		value, present := args[arg]
		if !present {
			continue
		}
		amount, ok := exactArgNumber(value)
		if !ok {
			continue // Check refuses it
		}
		total, err := spent(arg)
		if err != nil {
			return DailyCapReading{}, err
		}
		limit := *t.Args[arg].MaxPerDay
		r.Totals = append(r.Totals, fmt.Sprintf("%s: %s allowed today, max_per_day %s", arg, DecimalString(total), strconv.FormatFloat(limit, 'f', -1, 64)))
		after := new(big.Rat).Add(total, amount)
		if r.OverArg == "" && after.Cmp(exactBound(limit)) > 0 {
			r.OverArg, r.Rule = arg, "max_per_day."+arg
			r.Why = fmt.Sprintf("%s: today's total would be %s, over max_per_day %s", arg, DecimalString(after), strconv.FormatFloat(limit, 'f', -1, 64))
			if t.DeniesOnMismatch() {
				return r, nil
			}
		}
	}
	if t.MaxCallsPerDay != nil {
		calls, err := spent(CallCountKey)
		if err != nil {
			return DailyCapReading{}, err
		}
		limit := *t.MaxCallsPerDay
		r.Totals = append(r.Totals, fmt.Sprintf("calls: %s allowed today, max_calls_per_day %d", DecimalString(calls), limit))
		if r.OverArg == "" && new(big.Rat).Add(calls, big.NewRat(1, 1)).Cmp(big.NewRat(int64(limit), 1)) > 0 {
			r.OverArg, r.Rule = CallCountKey, "max_calls_per_day"
			r.Why = fmt.Sprintf("calls: %s already allowed today, max_calls_per_day %d", DecimalString(calls), limit)
		}
	}
	return r, nil
}

// DecimalString renders a running total exactly, without trailing zeros.
func DecimalString(r *big.Rat) string {
	if r.IsInt() {
		return r.Num().String()
	}
	return strings.TrimSuffix(strings.TrimRight(r.FloatString(12), "0"), ".")
}

// DailyCaps lists the arguments that carry max_per_day, in sorted order.
func (t ToolRule) DailyCaps() []string {
	var caps []string
	for _, k := range t.argKeys() {
		if t.Args[k].MaxPerDay != nil {
			caps = append(caps, k)
		}
	}
	return caps
}

func (t ToolRule) argKeys() []string {
	return slices.Sorted(maps.Keys(t.Args))
}

// ApprovalWindowOr parses approval_window; empty, unparsable, zero or
// negative = fallback, the operator_approval window.
func (t ToolRule) ApprovalWindowOr(fallback time.Duration) time.Duration {
	d, _ := time.ParseDuration(t.ApprovalWindow)
	if d <= 0 {
		return fallback
	}
	return d
}

// DeniesOnMismatch reports whether an argument mismatch is refused outright
// rather than escalated to a human.
func (t ToolRule) DeniesOnMismatch() bool {
	return strings.EqualFold(strings.TrimSpace(t.OnMismatch), "deny")
}

// RiskOf returns the rule's declared risk, defaulting to normal.
func (t ToolRule) RiskOf() string {
	switch strings.ToLower(strings.TrimSpace(t.Risk)) {
	case RiskLow:
		return RiskLow
	case RiskHigh:
		return RiskHigh
	default:
		return RiskNormal
	}
}

// Lookup returns the rule for a tool name, and whether one exists. An unknown
// tool has no rule and is therefore denied.
func (g ToolGateConfig) Lookup(name string) (ToolRule, bool) {
	for _, t := range g.Tools {
		if t.Name == name {
			return t, true
		}
	}
	return ToolRule{}, false
}
