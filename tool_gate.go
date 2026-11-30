package main

// The tool-call gate: `POST /gate/tool-call`, plus `GET /gate/tool-call/<id>`.
//
// draftcat's claim is to be the gate an agent cannot route around. For a
// declared pipeline that is structurally true — the engine runs the steps. For
// a harness that also calls MCP or SDK tools mid-run it was true only by
// convention: those calls never reached the gate at all, so an agent that could
// send an email through a tool could do it without anyone approving.
//
// This endpoint closes that. A harness asks permission for one specific tool
// call and gets a decision back, subject to the same allowlist, policy tiers,
// human approval and audit trail the pipeline steps use.
//
// Properties that matter more than convenience:
//
//   - Default deny. A tool nobody listed is refused, so forgetting to configure
//     a tool fails closed rather than open.
//   - The arguments are hashed into the approval. The human approves THOSE
//     arguments, and a harness that then calls the tool with different ones has
//     an audit trail that does not match.
//   - A rule can constrain the arguments themselves (`args:`). A call outside
//     the constraint never gets MORE freedom than one inside it: on a mismatch
//     the gate either asks a human or refuses, never allows silently.
//   - The gate holds for real harnesses. A decision that needs a human can be
//     collected asynchronously (`mode: async`, or `wait:` for a bounded hold)
//     so an HTTP client timeout does not turn into a lost decision, and the
//     open gate is written to pending_approvals first, so a restart mid-wait
//     is reconciled like any other interrupted gate.
//   - Identical calls do not multiply prompts. Inside repeat_window a call the
//     gate already denied is denied again without asking, an in-flight
//     identical call joins the pending decision, and a cap on repeats stops
//     an agent that loops on the same call from paging the operator forever.
//   - Silent refusals are not silent to the operator. A denial the gate made
//     on its own (unlisted tool, argument mismatch, repeat guard) is reported
//     to the operator channel, deduplicated so a looping agent does not spam.
//   - Refused attempts stay in the audit trail. Every decision has a signed
//     receipt, and so does a request the gate refused without deciding (one
//     it could not read or would not accept, a consume it would not grant).

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/renezander030/draftcat/internal/config"
	"github.com/renezander030/draftcat/internal/obs"
	statestore "github.com/renezander030/draftcat/internal/state"
)

// ToolCallRequest is what a harness sends to ask permission.
type ToolCallRequest struct {
	// ActionID is the caller's stable idempotency identity for the intended
	// side effect. Reusing it with the same binding returns the existing state;
	// reusing it with changed inputs is rejected.
	ActionID string `json:"action_id"`
	Tool     string `json:"tool"`
	// Args are the exact arguments the harness intends to call with. They are
	// hashed into the approval record, never stored raw.
	Args map[string]interface{} `json:"args"`
	// Definition optionally carries the tool's definition as the harness
	// exposes it to the model (name, description, input schema, annotations).
	// A rule with definition_sha256 or definition_file compares its canonical
	// hash; any other rule ignores it.
	Definition map[string]interface{} `json:"definition,omitempty"`
	// RunID optionally ties the call to a pipeline run for the audit trail.
	RunID string `json:"run_id"`
	// Agent names the caller, for the operator's benefit.
	Agent string `json:"agent"`
	// Mode selects how a human decision is delivered. "" or "sync" holds the
	// request until the operator decides or the approval window closes (the
	// v0.5.0 behavior). "async" answers 202 with an approval_id immediately;
	// the harness collects the decision from GET /gate/tool-call/<id>.
	Mode string `json:"mode"`
	// Wait bounds a sync hold ("30s"). When it elapses without a decision the
	// gate answers 202 pending with the approval_id instead of holding on, and
	// the approval keeps running server-side. Ignored in async mode.
	Wait string `json:"wait"`
	// ExpiresAt optionally narrows the permit validity window. The gate never
	// extends it beyond the approval window (the rule's approval_window, else
	// operator_approval).
	ExpiresAt string `json:"expires_at"`
	// Precondition optionally names the state of the target the call acts on
	// (a version, an ETag, a content digest). It is shown to the human and
	// bound into the permit; consuming the permit requires the same value, so
	// a target that changed after the decision is not acted on.
	Precondition string `json:"precondition"`

	// The call's bound identity, set once by HandleCall before any decision:
	// every response, ticket and receipt for this call carries these values.
	argsHash         string
	policyHash       string
	bindingHash      string
	expires          time.Time
	providedActionID bool
	approverID       int64
}

// ToolCallResponse is the gate's answer.
type ToolCallResponse struct {
	ActionID    string `json:"action_id,omitempty"`
	Decision    string `json:"decision"`         // "allow" | "deny" | "pending"
	State       string `json:"state,omitempty"`  // pending | allowed | denied | expired | consumed | revoked
	Permit      string `json:"permit,omitempty"` // "execute" only on the first successful consume
	Reason      string `json:"reason"`
	ArgsHash    string `json:"args_hash"`
	PolicyHash  string `json:"policy_hash,omitempty"`
	BindingHash string `json:"binding_hash,omitempty"`
	DecidedBy   string `json:"decided_by,omitempty"` // "allowlist" | "policy" | "operator" | "grant" | "repeat-guard"
	// Rule names the rule or condition behind a decision the gate made on its
	// own, so a denial can be traced to config without reading the audit log.
	Rule string `json:"rule,omitempty"`
	// ApprovalID identifies a decision that needs a human. It is set on every
	// human-path response, so a sync caller that later loses the connection
	// can still collect the decision.
	ApprovalID        string `json:"approval_id,omitempty"`
	Poll              string `json:"poll,omitempty"`
	Consume           string `json:"consume,omitempty"`
	ExpiresAt         string `json:"expires_at,omitempty"`
	ExecutionStatus   string `json:"execution_status,omitempty"`
	ResultHash        string `json:"result_hash,omitempty"`
	CompletedAt       string `json:"completed_at,omitempty"`
	ExecutionEvidence string `json:"execution_evidence,omitempty"`
	// ExecutionGrant is a signed statement of the consumed permit that the
	// tool can check before it acts (tool_gate.execution_grant).
	ExecutionGrant string `json:"execution_grant,omitempty"`
	unavailable    bool
	// trip marks a denial that counts toward tool_gate.trip.
	trip bool
}

const toolGatePath = "/gate/tool-call"

// toolGateStatusWaitCap bounds how long GET /gate/tool-call/<id>?wait= may
// hold. Long enough to be a useful long-poll, short enough that a harness
// behind a 2-minute proxy timeout never sees the proxy give up first.
const toolGateStatusWaitCap = 100 * time.Second

// toolTicketRetention is how long a decided ticket stays collectable.
const toolTicketRetention = time.Hour

// toolTicket is one human-path decision in flight or recently made.
type toolTicket struct {
	ID          string
	Tool        string
	Agent       string
	RunID       string
	ArgsHash    string
	PolicyHash  string
	BindingHash string
	Created     time.Time
	Expires     time.Time

	done      chan struct{}
	mu        sync.Mutex
	decided   bool
	decidedAt time.Time
	resp      ToolCallResponse
	cancel    context.CancelFunc
	// refused is set when the operator said no. A timeout or a failed channel
	// leaves it unset: silence is not a refusal, so the repeat guard asks again.
	refused bool
}

// wasRefused reports whether the operator refused this call.
func (t *toolTicket) wasRefused() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.refused
}

func (t *toolTicket) result() (ToolCallResponse, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.resp, t.decided
}

// pendingResponse is what a caller sees while the human has not decided.
func (t *toolTicket) pendingResponse() ToolCallResponse {
	return ToolCallResponse{
		ActionID:    t.ID,
		Decision:    "pending",
		State:       "pending",
		Reason:      "awaiting operator decision",
		ArgsHash:    t.ArgsHash,
		ApprovalID:  t.ID,
		Poll:        toolGatePath + "/" + t.ID,
		Consume:     toolGatePath + "/" + t.ID + "/consume",
		PolicyHash:  t.PolicyHash,
		BindingHash: t.BindingHash,
		ExpiresAt:   t.Expires.UTC().Format(time.RFC3339),
	}
}

// repeatEntry is the gate's memory of one (agent, tool, args) call inside
// repeat_window: the ticket that decided it (or is deciding it) and how many
// times a human has been asked about it.
type repeatEntry struct {
	ticket *toolTicket
	asks   int
	last   time.Time
}

// toolGate is the runtime behind the endpoint: config, the operator channel,
// and the in-memory state the repeat guard, the denial-notice dedup and the
// async tickets need. One per process; tests build their own.
type toolGate struct {
	cfg *config.Config
	ch  OperatorChannel
	now func() time.Time

	mu       sync.Mutex
	capMu    sync.Mutex // serializes decisions on tools with max_per_day or max_calls_per_day
	tickets  map[string]*toolTicket
	recent   map[string]*repeatEntry
	notified map[string]time.Time

	tripMu    sync.Mutex // guards the tool_gate.trip counts
	trips     map[string][]tripEvent
	tripSwept time.Time

	// shadow is the tool_gate.shadow candidate in force (nil = off), and
	// shadowEval decides a call under it.
	shadow     func() *shadowCandidate
	shadowEval func(config.ToolGateConfig, string, map[string]interface{}, map[string]interface{}, toolDailyTotal) (toolPolicyVerdict, error)
	shadowWG   sync.WaitGroup
}

func newToolGate(cfg *config.Config, ch OperatorChannel) *toolGate {
	g := &toolGate{
		cfg:      cfg,
		ch:       ch,
		now:      time.Now,
		tickets:  map[string]*toolTicket{},
		recent:   map[string]*repeatEntry{},
		notified: map[string]time.Time{},
		trips:    map[string][]tripEvent{},

		shadow:     liveShadow.Load,
		shadowEval: evaluateToolPolicy,
	}
	if state != nil {
		if err := state.ExpireToolActions(time.Now()); err != nil {
			log.Printf("[tool-gate] reconcile old permits: %v", err)
		}
	}
	return g
}

// handleToolCall decides one tool call. Kept as the one-line constructor the
// engine and the tests have always used.
//
// The response is intentionally boring: allow or deny plus a reason. A harness
// that cannot parse a rich structure can branch on one string, and a harness
// that ignores the response entirely was never gated to begin with — which is
// why this is a gate the operator puts in front of the tool, not a suggestion
// handed to the model.
func handleToolCall(cfg *config.Config, ch OperatorChannel) http.HandlerFunc {
	return newToolGate(cfg, ch).HandleCall
}

// approvalWindow is how long a call under rule waits for a human and its
// permit stays valid: the rule's approval_window, else operator_approval.
func (g *toolGate) approvalWindow(rule config.ToolRule) time.Duration {
	return rule.ApprovalWindowOr(g.cfg.Timeouts.OperatorApprovalWindow())
}

// HandleCall is POST /gate/tool-call.
func (g *toolGate) HandleCall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, ok := readRequestBody(w, r, 1<<20)
	if !ok {
		return
	}
	// A request the gate refuses before deciding is recorded like a denial:
	// its receipt keeps the attempt.
	var req ToolCallRequest
	if err := decodeStrictJSON(body, &req); err != nil {
		sum := sha256.Sum256(body)
		g.recordRequestRefusal(r, ToolCallRequest{}, "", "sha256:"+hex.EncodeToString(sum[:]), "malformed json")
		http.Error(w, "malformed json", http.StatusBadRequest)
		return
	}
	argsHash, askedID := hashToolArgs(req.Args), req.ActionID
	refuse := func(code int, msg string) {
		g.recordRequestRefusal(r, req, askedID, argsHash, msg)
		http.Error(w, msg, code)
	}
	if req.Tool == "" {
		g.recordRequestRefusal(r, req, askedID, argsHash, "no tool named")
		writeToolDecision(w, http.StatusOK, ToolCallResponse{
			Decision: "deny", Reason: "no tool named",
		})
		return
	}
	caller := gateCallerFrom(r.Context())
	if caller != nil {
		if req.Agent != "" && req.Agent != caller.Name {
			g.recordRequestRefusal(r, req, askedID, argsHash,
				fmt.Sprintf("agent %q does not match the caller token (caller %s)", clipReason(req.Agent), caller.Name))
			http.Error(w, "agent does not match the caller token", http.StatusForbidden)
			return
		}
		req.Agent = caller.Name
	}
	req.providedActionID = strings.TrimSpace(req.ActionID) != ""
	if !req.providedActionID {
		// Compatibility for v0.6 clients. Stable retries require callers to
		// persist and resend the returned action_id.
		req.ActionID = newToolTicketID()
	}
	if !validActionID(req.ActionID) {
		refuse(http.StatusBadRequest, "action_id must be 1-128 URL-safe characters")
		return
	}
	if !validPrecondition(req.Precondition) {
		refuse(http.StatusBadRequest, "precondition must be at most 512 printable characters")
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode != "" && mode != "sync" && mode != "async" {
		refuse(http.StatusBadRequest, `mode must be "sync" or "async"`)
		return
	}
	async := mode == "async"
	var wait time.Duration
	if !async && strings.TrimSpace(req.Wait) != "" {
		d, perr := time.ParseDuration(strings.TrimSpace(req.Wait))
		if perr != nil || d < 0 {
			refuse(http.StatusBadRequest, `wait must be a duration like "30s"`)
			return
		}
		wait = d
	}

	rule, listed := g.cfg.ToolGate.Lookup(req.Tool)
	policyHash := g.policyHash(req.Tool, rule, listed)
	expires := g.now().Add(g.approvalWindow(rule))
	if state != nil {
		expires = expires.Truncate(time.Second)
	}
	if strings.TrimSpace(req.ExpiresAt) != "" {
		requested, err := time.Parse(time.RFC3339, req.ExpiresAt)
		if err != nil || !requested.After(g.now()) {
			refuse(http.StatusBadRequest, "expires_at must be a future RFC3339 timestamp")
			return
		}
		if requested.Before(expires) {
			expires = requested
		}
	} else {
		g.mu.Lock()
		existing := g.tickets[req.ActionID]
		g.mu.Unlock()
		if existing != nil {
			expires = existing.Expires
		} else if state != nil {
			if a, err := state.ToolAction(req.ActionID); err == nil {
				expires = a.ExpiresAt
			}
		}
	}
	req.argsHash, req.policyHash, req.expires = argsHash, policyHash, expires
	req.bindingHash = hashToolBinding(req, argsHash, policyHash, expires)
	replay, code, handled := g.reserveAction(req)
	if handled {
		if code == http.StatusConflict {
			// The action_id is bound to other data: the receipt keeps the
			// binding this request tried to put under it.
			g.recordRequestRefusal(r, req, req.ActionID, argsHash, replay.Reason)
		}
		writeToolDecision(w, code, replay)
		return
	}

	// Arguments under max_per_day and calls under max_calls_per_day count
	// toward a running total, and capped decisions are made one at a time, so
	// two calls cannot both fit under a total only one of them fits under. The
	// lock is never held while a human decides.
	unlockCaps := func() {}
	if listed && rule.Capped() {
		g.capMu.Lock()
		unlockCaps = sync.OnceFunc(g.capMu.Unlock)
		defer unlockCaps()
	}
	var verdict toolPolicyVerdict
	var err error
	shadow := func() {}
	if deny, frozen := g.frozen(); frozen {
		log.Printf("[tool-gate] DENY %s (%s) agent=%q", req.Tool, deny.Reason, req.Agent)
		verdict = deny
	} else if deny, frozen := g.agentFrozen(req.Agent); frozen {
		log.Printf("[tool-gate] DENY %s (%s) agent=%q", req.Tool, deny.Reason, req.Agent)
		verdict = deny
	} else if deny, refused := callerDenial(caller, req.Tool); refused {
		verdict = deny
	} else {
		verdict, err = g.decidePolicy(req, rule, listed)
		if err == nil {
			// The candidate is compared on the rules' own verdict, before a
			// grant answers it, and only after the live answer is out.
			shadow = g.shadowAfter(req, verdict)
		}
	}
	defer shadow()
	if err != nil {
		log.Printf("[tool-gate] DENY %s (%v) agent=%q", req.Tool, err, req.Agent)
		verdict = toolPolicyVerdict{Decision: "deny", DecidedBy: "policy", Rule: "max_per_day",
			Reason: "the daily total could not be read — the gate denies rather than guesses"}
	}

	// A standing grant stands in for the operator on a plain require_approval
	// ask. It is taken while the cap lock is held, so a grant cannot carry a
	// call past a daily total the rules just checked.
	// An operator's refusal of this exact call outranks a grant: the call goes
	// on to the repeat guard, which answers with that refusal.
	if verdict.Grantable && !g.recentlyRefused(req) {
		if gv, approver, ok := g.grantVerdict(req); ok {
			verdict, req.approverID = gv, approver
		}
	}

	switch verdict.Decision {
	case "deny":
		switch verdict.Class {
		case "unlisted":
			if verdict.Rule == "caller.tools" {
				log.Printf("[tool-gate] DENY %s (not in the caller's tools) agent=%q", req.Tool, req.Agent)
				break
			}
			log.Printf("[tool-gate] DENY %s (not in the allowlist) agent=%q", req.Tool, req.Agent)
		case "mismatch":
			log.Printf("[tool-gate] DENY %s (args mismatch: %s) agent=%q", req.Tool, strings.TrimPrefix(verdict.Rule, "args."), req.Agent)
		case "cap":
			log.Printf("[tool-gate] DENY %s (%s) agent=%q", req.Tool, verdict.Reason, req.Agent)
		}
		if verdict.Class != "" {
			g.notifyDenial(req, verdict.Class, verdict.Reason)
		}
		// A denial with a Class is the rules refusing the call itself; a
		// freeze or an unreadable total says nothing about the agent.
		resp := g.finishAction(req, ToolCallResponse{
			Decision: "deny", Reason: verdict.Reason, DecidedBy: verdict.DecidedBy, Rule: verdict.Rule,
			trip: verdict.Class != "",
		})
		writeToolDecision(w, http.StatusOK, resp)
		return
	case "allow":
		// A listed tool that does not require approval is allowed on the
		// strength of being listed: that IS an operator decision, made in
		// config and reviewable, and it is recorded as one.
		if verdict.DecidedBy == "grant" {
			log.Printf("[tool-gate] ALLOW %s (%s) agent=%q", req.Tool, verdict.Reason, req.Agent)
		} else {
			log.Printf("[tool-gate] ALLOW %s (allowlisted, risk=%s) agent=%q", req.Tool, rule.RiskOf(), req.Agent)
		}

		resp := g.finishAction(req, ToolCallResponse{
			Decision: "allow", Reason: verdict.Reason, DecidedBy: verdict.DecidedBy, Rule: verdict.Rule,
		})
		writeToolDecision(w, http.StatusOK, resp)
		return
	}
	unlockCaps()
	// The live decision is to ask a human: compare now, not after the hold.
	shadow()

	// Needs a human.
	if g.ch == nil {
		resp := g.finishAction(req, ToolCallResponse{
			Decision: "deny", Reason: "tool requires approval but no operator channel is running",
		})
		writeToolDecision(w, http.StatusOK, resp)
		return
	}

	// The repeat guard: what does the gate already know about this exact call?
	tk, remembered, ok := g.repeatCheck(req, rule)
	if ok {
		// A remembered decision — no prompt.
		writeToolDecision(w, http.StatusOK, g.finishAction(req, remembered))
		return
	}
	if tk != nil && tk.ID != req.ActionID {
		if !req.providedActionID {
			if state != nil {
				if err := state.DecideToolAction(req.ActionID, "denied", "deny", "joined identical pending action", "repeat-guard", g.now()); err != nil {
					writeToolDecision(w, http.StatusServiceUnavailable, unavailableToolResponse(req.ActionID))
					return
				}
			}
			writeToolDecision(w, http.StatusAccepted, tk.pendingResponse())
			return
		}
		reason := "an identical action is already pending under action_id " + tk.ID
		resp := g.finishAction(req, ToolCallResponse{
			Decision: "deny", Reason: reason, DecidedBy: "repeat-guard", Rule: "pending_duplicate", trip: true,
		})
		writeToolDecision(w, http.StatusConflict, resp)
		return
	}
	if tk == nil {
		// Fresh ask. The approval context is the request's own in the plain
		// sync case (a harness that hangs up cancels the gate, as before) and
		// detached whenever the caller may legitimately come back later.
		tk = g.newTicket(req)
		parent := r.Context()
		if async || wait > 0 {
			parent = context.Background()
		}
		go g.askHuman(parent, tk, req, rule, verdict)
	}

	if async {
		writeToolDecision(w, http.StatusAccepted, tk.pendingResponse())
		return
	}
	hold := g.approvalWindow(rule)
	if wait > 0 && wait < hold {
		hold = wait
	}
	select {
	case <-tk.done:
		resp, _ := tk.result()
		writeToolDecision(w, http.StatusOK, resp)
	case <-time.After(hold):
		if wait > 0 {
			writeToolDecision(w, http.StatusAccepted, tk.pendingResponse())
			return
		}
		// The window closed with no decision; the asker resolves the ticket as
		// a timeout deny on its own clock, so report that rather than racing it.
		select {
		case <-tk.done:
		case <-time.After(2 * time.Second):
		}
		resp, decided := tk.result()
		if !decided {
			resp = ToolCallResponse{ActionID: tk.ID, Decision: "deny", State: "denied",
				Reason:   "approval timed out - the gate denies rather than assumes yes",
				ArgsHash: argsHash, PolicyHash: tk.PolicyHash, BindingHash: tk.BindingHash, ApprovalID: tk.ID}
		}
		writeToolDecision(w, http.StatusOK, resp)
	case <-r.Context().Done():
		// The harness hung up. The asker sees the same cancellation in the
		// plain sync case and records the timeout; nothing to write.
	}
}

// HandleStatus serves GET /gate/tool-call/<action_id> and the atomic
// POST /gate/tool-call/<action_id>/consume transition.
func (g *toolGate) HandleStatus(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, toolGatePath), "/")
	parts := strings.Split(rest, "/")
	if rest == "" || len(parts) > 2 || !validActionID(parts[0]) {
		http.Error(w, "approval id required", http.StatusNotFound)
		return
	}
	id := parts[0]
	// A caller reaches only the actions it asked for; any other id looks
	// unknown to it.
	if c := gateCallerFrom(r.Context()); c != nil {
		if agent, ok := g.actionAgent(id); ok && agent != c.Name {
			writeToolDecision(w, http.StatusNotFound, unknownToolResponse(id))
			return
		}
	}
	if len(parts) == 2 {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch parts[1] {
		case "consume":
			g.handleConsume(w, r, id)
		case "revoke":
			g.handleRevoke(w, r, id)
		case "complete":
			g.handleComplete(w, r, id)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	tk := g.ticket(id)
	if q := strings.TrimSpace(r.URL.Query().Get("wait")); q != "" {
		d, err := time.ParseDuration(q)
		if err != nil || d < 0 {
			http.Error(w, `wait must be a duration like "30s"`, http.StatusBadRequest)
			return
		}
		if d > toolGateStatusWaitCap {
			d = toolGateStatusWaitCap
		}
		if tk != nil {
			select {
			case <-tk.done:
			case <-time.After(d):
			case <-r.Context().Done():
				return
			}
		}
	}
	resp, code := g.actionResponse(id)
	writeToolDecision(w, code, resp)
}

func (g *toolGate) handleConsume(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		BindingHash  string `json:"binding_hash"`
		Precondition string `json:"precondition"`
	}
	raw, ok := readRequestBody(w, r, 4096)
	if !ok {
		return
	}
	if err := decodeStrictJSON(raw, &body); err != nil {
		g.refuseConsume(id, "malformed json")
		http.Error(w, "malformed json", http.StatusBadRequest)
		return
	}
	if state == nil {
		writeToolDecision(w, http.StatusServiceUnavailable, unavailableToolResponse(id))
		return
	}
	resp, code := g.actionResponse(id)
	if code != http.StatusOK {
		writeToolDecision(w, code, resp)
		return
	}
	if body.BindingHash == "" || body.BindingHash != resp.BindingHash || resp.State != "allowed" {
		why := "permit is " + resp.State
		if body.BindingHash == "" || body.BindingHash != resp.BindingHash {
			why = "binding_hash does not match this action"
		}
		g.refuseConsume(id, why)
		resp.Permit = ""
		writeToolDecision(w, http.StatusConflict, resp)
		return
	}
	// A frozen gate refuses the permit like a denied one. The permit itself is
	// untouched, so it can be consumed again once the freeze is lifted.
	if deny, frozen := g.frozen(); frozen {
		g.refuseConsume(id, deny.Reason)
		resp.Permit, resp.Consume = "", ""
		resp.Decision, resp.Rule, resp.Reason = deny.Decision, deny.Rule, deny.Reason
		writeToolDecision(w, http.StatusConflict, resp)
		return
	}
	a, err := state.ToolAction(id)
	if err != nil {
		writeToolDecision(w, http.StatusServiceUnavailable, unavailableToolResponse(id))
		return
	}
	// So does a frozen agent's, for the permits it holds.
	if deny, frozen := g.agentFrozen(a.Agent); frozen {
		g.refuseConsume(id, deny.Reason)
		resp.Permit, resp.Consume = "", ""
		resp.Decision, resp.Rule, resp.Reason = deny.Decision, deny.Rule, deny.Reason
		writeToolDecision(w, http.StatusConflict, resp)
		return
	}
	// A caller spends a permit only while it may still call the tool: a
	// restart that took the tool off its list ends what it was approved for
	// before. The permit is left unspent, and the operator is told.
	if deny, refused := callerDenial(gateCallerFrom(r.Context()), a.Tool); refused {
		g.refuseConsume(id, deny.Reason) // a receipt, as for every other refused consume
		log.Printf("[tool-gate] DENY consume %s (not in the caller's tools) agent=%q", a.Tool, a.Agent)
		g.notifyDenial(ToolCallRequest{Agent: a.Agent, Tool: a.Tool, argsHash: a.ArgsHash}, deny.Class, deny.Reason)
		resp.Permit, resp.Consume = "", ""
		resp.Decision, resp.Rule, resp.Reason = deny.Decision, deny.Rule, deny.Reason
		writeToolDecision(w, http.StatusConflict, resp)
		return
	}
	if ok, why := preconditionHolds(a, body.Precondition); !ok {
		g.refuseConsume(id, why)
		resp.Permit, resp.Rule, resp.Reason = "", "precondition_failed", why
		writeToolDecision(w, http.StatusConflict, resp)
		return
	}
	now := g.now()
	e, err := toolConsumptionReceipt(a, now)
	if err != nil {
		writeToolDecision(w, http.StatusServiceUnavailable, unavailableToolResponse(id))
		return
	}
	a, consumed, err := state.ConsumeToolActionWithReceipt(id, body.BindingHash, now, e)
	if err != nil {
		writeToolDecision(w, http.StatusServiceUnavailable, unavailableToolResponse(id))
		return
	}
	resp = responseFromToolAction(a)
	g.updateTicket(id, resp)
	if !consumed {
		why := "permit is " + a.Status
		if a.Status == "allowed" {
			// Still allowed with the binding matched: only the expiry stood in the way.
			why = "permit expired before consumption"
		}
		g.refuseConsume(id, why)
		writeToolDecision(w, http.StatusConflict, resp)
		return
	}
	resp.Decision, resp.Permit = "allow", "execute"
	resp.ExecutionStatus = "unreported"
	resp.Reason = "permit consumed; execute this bound action once"
	if key := g.cfg.ToolGate.ExecutionGrant.Secret(); len(key) > 0 {
		resp.ExecutionGrant = signExecutionGrant(key, executionGrantFor(a, now))
	}
	writeToolDecision(w, http.StatusOK, resp)
}

// newTicket registers a fresh human-path decision and remembers the call for
// the repeat guard. Also the moment old tickets are swept.
func (g *toolGate) newTicket(req ToolCallRequest) *toolTicket {
	now := g.now()
	tk := ticketFor(req, now)
	g.mu.Lock()
	defer g.mu.Unlock()
	// Sweep: decided tickets past retention, repeat-guard memory past its
	// window, denial-notice dedup past its window. All three are bounded by
	// the rate of distinct calls, so a busy gate does not grow without limit.
	for id, old := range g.tickets {
		old.mu.Lock()
		stale := (old.decided && now.Sub(old.decidedAt) > toolTicketRetention) ||
			(!old.decided && now.Sub(old.Expires) > toolTicketRetention)
		old.mu.Unlock()
		if stale {
			delete(g.tickets, id)
		}
	}
	if window := g.cfg.ToolGate.RepeatWindowOrDefault(); window > 0 {
		for k, e := range g.recent {
			if now.Sub(e.last) > window {
				delete(g.recent, k)
			}
		}
	}
	if window := g.cfg.ToolGate.NotifyWindowOrDefault(); window > 0 {
		for k, at := range g.notified {
			if now.Sub(at) > window {
				delete(g.notified, k)
			}
		}
	}
	g.tickets[tk.ID] = tk
	key := repeatKey(req)
	e := g.recent[key]
	if e == nil {
		e = &repeatEntry{}
		g.recent[key] = e
	}
	e.ticket = tk
	e.asks++
	e.last = now
	return tk
}

// ticketFor is the in-memory ticket of a bound call, created at now.
func ticketFor(req ToolCallRequest, now time.Time) *toolTicket {
	return &toolTicket{
		ID: req.ActionID, Tool: req.Tool, Agent: req.Agent, RunID: req.RunID, ArgsHash: req.argsHash,
		PolicyHash: req.policyHash, BindingHash: req.bindingHash,
		Created: now, Expires: req.expires, done: make(chan struct{}),
	}
}

func repeatKey(req ToolCallRequest) string {
	return req.Agent + "\x00" + req.Tool + "\x00" + req.argsHash
}

// recentlyRefused reports whether the operator refused this exact call (same
// agent, tool and arguments) inside repeat_window.
func (g *toolGate) recentlyRefused(req ToolCallRequest) bool {
	window := g.cfg.ToolGate.RepeatWindowOrDefault()
	if window <= 0 {
		return false
	}
	g.mu.Lock()
	e := g.recent[repeatKey(req)]
	var tk *toolTicket
	if e != nil && g.now().Sub(e.last) <= window {
		tk = e.ticket
	}
	g.mu.Unlock()
	if tk == nil {
		return false
	}
	resp, decided := tk.result()
	return decided && resp.Decision == "deny" && tk.wasRefused()
}

// repeatCheck consults the gate's memory of this exact call. It returns:
//
//   - (ticket, _, false) when an identical call is still being decided — the
//     caller joins it instead of opening a second prompt;
//   - (nil, verdict, true) when the memory settles it without a human: a
//     denial inside the window, a remembered approval, or the repeat cap;
//   - (nil, _, false) when the human must be asked afresh.
func (g *toolGate) repeatCheck(req ToolCallRequest, rule config.ToolRule) (*toolTicket, ToolCallResponse, bool) {
	window := g.cfg.ToolGate.RepeatWindowOrDefault()
	if window <= 0 {
		return nil, ToolCallResponse{}, false
	}
	now := g.now()
	key := repeatKey(req)

	g.mu.Lock()
	e := g.recent[key]
	if e != nil && now.Sub(e.last) > window {
		delete(g.recent, key)
		e = nil
	}
	var tk *toolTicket
	asks := 0
	if e != nil {
		tk = e.ticket
		asks = e.asks
	}
	g.mu.Unlock()
	if tk == nil {
		return nil, ToolCallResponse{}, false
	}

	resp, decided := tk.result()
	if !decided {
		return tk, ToolCallResponse{}, false
	}
	ago := now.Sub(tk.decidedAt).Round(time.Second)
	switch resp.Decision {
	case "deny":
		if !tk.wasRefused() {
			// The operator did not answer, or the channel failed: ask again.
			break
		}
		reason := fmt.Sprintf("repeat of a call denied %s ago (%s) — not asking again inside repeat_window", ago, resp.Reason)
		log.Printf("[tool-gate] DENY %s (repeat guard: denied %s ago) agent=%q", req.Tool, ago, req.Agent)

		g.notifyDenial(req, "repeat", reason)
		return nil, ToolCallResponse{Decision: "deny", Reason: reason,
			DecidedBy: "repeat-guard", Rule: "repeat_window", ApprovalID: tk.ID, trip: true}, true
	case "allow":
		if rule.RememberApproval {
			reason := fmt.Sprintf("identical call approved %s ago — remember_approval reuses it inside repeat_window", ago)
			log.Printf("[tool-gate] ALLOW %s (repeat guard: approved %s ago) agent=%q", req.Tool, ago, req.Agent)

			return nil, ToolCallResponse{Decision: "allow", Reason: reason,
				DecidedBy: "repeat-guard", Rule: "remember_approval", ApprovalID: tk.ID}, true
		}
	}
	if capN := g.cfg.ToolGate.MaxRepeats; capN > 0 && asks >= capN {
		reason := fmt.Sprintf("asked %d times inside repeat_window — max_repeats reached, not asking again", asks)
		log.Printf("[tool-gate] DENY %s (repeat guard: %d asks) agent=%q", req.Tool, asks, req.Agent)

		g.notifyDenial(req, "max_repeats", reason)
		return nil, ToolCallResponse{Decision: "deny", Reason: reason,
			DecidedBy: "repeat-guard", Rule: "max_repeats", trip: true}, true
	}
	return nil, ToolCallResponse{}, false
}

// askHuman runs one human-path decision to its end and resolves the ticket.
// The gate is written to pending_approvals before the prompt leaves, so a
// process that dies mid-wait is reconciled at next boot like a pipeline gate.
func (g *toolGate) askHuman(parent context.Context, tk *toolTicket, req ToolCallRequest, rule config.ToolRule, verdict toolPolicyVerdict) {
	pendingID, err := state.BeginApproval("tool-gate", req.Tool, tk.ArgsHash, 1, tk.Created, tk.Expires)
	if err != nil {
		g.updateTicket(tk.ID, unavailableToolResponse(tk.ID))
		return
	}
	draft := fmt.Sprintf("[draftcat] Tool call awaiting approval\n\nagent: %s\ntool:  %s\nrisk:  %s\nargs:  %s", orDash(req.Agent), req.Tool, rule.RiskOf(), prettyArgs(req.Args))
	if verdict.Why != "" {
		draft += "\nrule:  " + verdict.Why
	}
	for _, line := range verdict.Totals {
		draft += "\ntoday: " + line
	}
	if req.Precondition != "" {
		draft += "\ntarget: " + req.Precondition
	}
	draft += "\n\nargs sha256: " + tk.ArgsHash
	timeout := tk.Expires.Sub(g.now())
	ctx, cancel := withGateMetaTimeout(parent, req.RunID, req.Tool, rule.RiskOf(), timeout)
	defer cancel()
	tk.mu.Lock()
	if tk.decided {
		tk.mu.Unlock()
		_ = state.ResolveApproval(pendingID)
		return
	}
	tk.cancel = cancel
	tk.mu.Unlock()
	if verdict.Grantable && state != nil {
		// A call asked only because the rule requires approval may be
		// approved together with the same call for the next hour.
		ctx = withAllowOffer(ctx, allowSameCallFor)
	}
	dec, derr := g.ch.SendForApproval(ctx, draft, nil)
	if err := state.ResolveApproval(pendingID); err != nil {
		g.updateTicket(tk.ID, unavailableToolResponse(tk.ID))
		return
	}
	if resp, decided := tk.result(); decided && resp.State != "pending" {
		return
	}
	req.approverID = dec.ApproverID
	// Only an operator's refusal counts toward the trip: a timeout or a
	// failed channel says nothing about the agent.
	resp := ToolCallResponse{Decision: "deny", Reason: "operator did not approve", DecidedBy: "operator"}
	switch {
	case derr != nil:
		resp.Reason = "approval failed: " + derr.Error()
	case dec.Action == "timeout":
		resp.Reason = "approval timed out — the gate denies rather than assumes yes"
	case dec.Action == "approve":
		resp.Decision, resp.Reason = "allow", "operator approved"
		if dec.AllowFor > 0 && verdict.Grantable {
			resp.Reason += g.allowSameCall(req, dec)
		}
	default:
		resp.trip = true
	}
	g.finishAction(req, resp)
}

// decidePolicy records the call's capped amounts, then evaluates the rules
// against today's totals in the state store.
func (g *toolGate) decidePolicy(req ToolCallRequest, rule config.ToolRule, listed bool) (toolPolicyVerdict, error) {
	day := statestore.UTCDay(g.now())
	if listed {
		if amounts := rule.CappedAmounts(req.Args); len(amounts) > 0 {
			if err := state.RecordToolActionAmounts(req.ActionID, day, amounts); err != nil {
				return toolPolicyVerdict{}, err
			}
		}
	}
	return evaluateToolPolicy(g.cfg.ToolGate, req.Tool, req.Args, req.Definition, func(tool, arg string) (*big.Rat, error) {
		return state.ToolArgTotal(tool, arg, day)
	})
}

// notifyDenial tells the operator about a refusal the gate made on its own.
// One notice per agent+tool+class inside notify_window: an agent that loops
// on a denied call produces one line, not a page of them.
func (g *toolGate) notifyDenial(req ToolCallRequest, class, reason string) {
	if g.ch == nil || !g.cfg.ToolGate.NotifyDenialsOn() {
		return
	}
	now := g.now()
	key := req.Agent + "\x00" + req.Tool + "\x00" + class
	g.mu.Lock()
	if last, seen := g.notified[key]; seen && now.Sub(last) < g.cfg.ToolGate.NotifyWindowOrDefault() {
		g.mu.Unlock()
		return
	}
	g.notified[key] = now
	g.mu.Unlock()

	msg := fmt.Sprintf("[tool-gate] DENIED %s (agent: %s)\nreason: %s\nargs sha256: %s",
		req.Tool, orDash(req.Agent), reason, req.argsHash)
	if err := g.ch.Send(msg); err != nil {
		log.Printf("[tool-gate] denial notice failed: %v", err)
	}
}

func newToolTicketID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failing is a broken host; fall back to time so the gate
		// keeps working, and the id is still unique per process.
		return fmt.Sprintf("tc_%d", time.Now().UnixNano())
	}
	return "tc_" + hex.EncodeToString(b)
}

// withGateMetaTimeout builds the approval context for a tool call, carrying the
// same run/step/risk metadata a pipeline gate would, so a relay renders a tool
// call and a pipeline step the same way.
func withGateMetaTimeout(parent context.Context, runID, tool, risk string, timeout time.Duration) (context.Context, func()) {
	base := withRun(parent, runID, "tool-gate")
	base = withStep(base, tool)
	base = withGateMeta(base, risk, budgetSnapshot{})
	return context.WithTimeout(base, timeout)
}

// hashToolArgs canonicalises the arguments and hashes them, so an approval is
// bound to the exact call the harness proposed. encoding/json sorts map keys,
// which is what makes the hash stable across callers.
func hashToolArgs(args map[string]interface{}) string {
	canonical, err := json.Marshal(args)
	if err != nil {
		canonical = []byte(fmt.Sprintf("%v", args))
	}
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func validActionID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == ':' {
			continue
		}
		return false
	}
	return true
}

func (g *toolGate) policyHash(tool string, rule config.ToolRule, listed bool) string {
	return hashCanonical(struct {
		ToolPolicy     string
		Enabled        bool
		ApprovalWindow int64
		Telegram       config.TelegramConfig
		Relay          config.RelayConfig
	}{hashToolPolicy(tool, rule, listed), g.cfg.ToolGate.Enabled, int64(g.approvalWindow(rule)), g.cfg.Telegram, g.cfg.Relay})
}

func hashToolPolicy(tool string, rule config.ToolRule, listed bool) string {
	// A definition_file hashes as the definition_sha256 it stands for, so a
	// pin moved into a file keeps the policy hash. A file not yet read still
	// hashes apart from no pin at all.
	if rule.DefinitionFile != "" && rule.DefinitionSHA256 == "" {
		rule.DefinitionSHA256 = "unread " + rule.DefinitionFile
		if p := rule.Pinned(); p != nil {
			rule.DefinitionSHA256 = p.SHA256
		}
	}
	return hashCanonical(struct {
		Tool   string          `json:"tool"`
		Listed bool            `json:"listed"`
		Rule   config.ToolRule `json:"rule"`
	}{Tool: tool, Listed: listed, Rule: rule})
}

func hashToolBinding(req ToolCallRequest, argsHash, policyHash string, expires time.Time) string {
	return toolBindingHash(req.ActionID, req.Agent, req.Tool, req.RunID, argsHash, policyHash, expires, req.Precondition)
}

// toolBindingHash is the permit's binding. A call without a precondition
// keeps the version 2 binding; one with a precondition binds it as version 3.
func toolBindingHash(actionID, agent, tool, runID, argsHash, policyHash string, expires time.Time, precondition string) string {
	version := 2
	if precondition != "" {
		version = 3
	}
	return hashCanonical(struct {
		Version      int    `json:"version"`
		ActionID     string `json:"action_id"`
		Agent        string `json:"agent"`
		Tool         string `json:"tool"`
		RunID        string `json:"run_id"`
		ArgsHash     string `json:"args_hash"`
		PolicyHash   string `json:"policy_hash"`
		ExpiresAt    int64  `json:"expires_at"`
		Precondition string `json:"precondition,omitempty"`
	}{version, actionID, agent, tool, runID, argsHash, policyHash, expires.Unix(), precondition})
}

func responseFromToolAction(a statestore.ToolAction) ToolCallResponse {
	decision := a.Decision
	if decision == "" {
		decision = "pending"
	}
	resp := ToolCallResponse{
		ActionID: a.ActionID, Decision: decision, State: a.Status, Reason: a.Reason,
		ArgsHash: a.ArgsHash, PolicyHash: a.PolicyHash, BindingHash: a.BindingHash,
		DecidedBy: a.DecidedBy, ApprovalID: a.ActionID,
		Poll:      toolGatePath + "/" + a.ActionID,
		ExpiresAt: a.ExpiresAt.UTC().Format(time.RFC3339),
	}
	if a.Status == "pending" && resp.Reason == "" {
		resp.Reason = "awaiting operator decision"
	}
	if a.Status == "allowed" {
		resp.Consume = toolGatePath + "/" + a.ActionID + "/consume"
		if resp.Reason == "" {
			resp.Reason = "decision allows this action; consume the permit before executing"
		}
	}

	resp.ExecutionStatus = "not_started"
	if a.Status == "consumed" {
		resp.ExecutionStatus = "unreported"
		resp.Permit = ""
		resp.Reason = "permit already consumed"
	}
	if a.Status == "expired" || a.Status == "revoked" {
		resp.Decision = "deny"
	}
	return resp
}

// reserveAction is the idempotency gate. The first request reserves its action
// id; matching retries return the existing state and drift is rejected.
func (g *toolGate) reserveAction(req ToolCallRequest) (ToolCallResponse, int, bool) {
	if state != nil {
		a, created, err := state.ReserveToolAction(statestore.ToolAction{ActionID: req.ActionID, Tool: req.Tool, Agent: req.Agent, RunID: req.RunID, ArgsHash: req.argsHash, PolicyHash: req.policyHash, BindingHash: req.bindingHash, CreatedAt: g.now(), UpdatedAt: g.now(), ExpiresAt: req.expires})
		if err != nil {
			if a.ActionID != "" && a.BindingHash != req.bindingHash {
				return ToolCallResponse{ActionID: req.ActionID, Decision: "deny", State: "denied", Reason: "action_id is already bound to different action data"}, http.StatusConflict, true
			}
			return unavailableToolResponse(req.ActionID), http.StatusServiceUnavailable, true
		}
		if !created {
			resp, code := g.actionResponse(req.ActionID)
			if resp.State == "pending" && code == http.StatusOK {
				code = http.StatusAccepted
			}
			return resp, code, true
		}
		return ToolCallResponse{}, 0, false
	}
	tk := g.ticket(req.ActionID)
	if tk == nil {
		return ToolCallResponse{}, 0, false
	}
	if tk.BindingHash != req.bindingHash {
		return ToolCallResponse{ActionID: req.ActionID, Decision: "deny", State: "denied", Reason: "action_id is already bound to different action data"}, http.StatusConflict, true
	}
	resp, code := g.actionResponse(req.ActionID)
	if resp.State == "pending" && code == http.StatusOK {
		code = http.StatusAccepted
	}
	return resp, code, true
}

// finishAction records the decision on a bound call: it stamps the call's
// identity and permit window on resp, seals the decision receipt, and resolves
// the call's ticket. Callers name only the decision.
func (g *toolGate) finishAction(req ToolCallRequest, resp ToolCallResponse) ToolCallResponse {
	countTrip, tripReason := resp.Decision == "deny" && resp.trip, resp.Reason
	now := g.now()
	expires := req.expires
	resp.ActionID, resp.ApprovalID = req.ActionID, req.ActionID
	resp.ArgsHash, resp.PolicyHash, resp.BindingHash = req.argsHash, req.policyHash, req.bindingHash
	resp.ExpiresAt = expires.UTC().Format(time.RFC3339)
	resp.Poll = toolGatePath + "/" + req.ActionID
	resp.State = "denied"
	decision := "deny"
	if resp.Decision == "allow" {
		resp.State = "allowed"
		resp.Consume = toolGatePath + "/" + req.ActionID + "/consume"
		resp.Reason += "; consume the permit before executing"
		decision = "policy_approve"
		if resp.DecidedBy == "operator" {
			decision = "approve"
		}
	}
	if !now.Before(expires) {
		// A decision past the window releases nothing. An approval is
		// recorded as the expired permit it became; a denial keeps its own
		// reason, so an approval that timed out says so on its receipt.
		if resp.Decision == "allow" {
			resp.Reason = "permit expired before consumption"
		}
		resp.Decision, resp.State, resp.Consume = "deny", "expired", ""
		decision = "deny"
	}
	if state != nil {
		e, err := toolDecisionReceipt(req, decision, resp.Reason, now)
		if err != nil {
			resp = unavailableToolResponse(req.ActionID)
		} else {
			a, err := state.DecideToolActionWithReceipt(req.ActionID, map[string]string{"allow": "allowed", "deny": "denied"}[resp.Decision], resp.Decision, resp.Reason, resp.DecidedBy, now, e)
			if err != nil {
				resp = unavailableToolResponse(req.ActionID)
			} else {
				old := resp
				resp = responseFromToolAction(a)
				if a.Status == old.State {
					resp.Rule = old.Rule
				}
			}
		}
	}
	obs.RecordApproval("tool-gate", req.Tool, decision)
	if countTrip {
		// Counted before the ticket resolves: the call that trips is answered
		// with its own reason, and the agent's next call meets the freeze.
		g.countDenial(req, tripReason)
	}
	g.mu.Lock()
	tk := g.tickets[req.ActionID]
	if tk == nil {
		tk = ticketFor(req, now)
		g.tickets[tk.ID] = tk
	}
	g.mu.Unlock()
	if countTrip {
		tk.mu.Lock()
		tk.refused = true
		tk.mu.Unlock()
	}
	g.updateTicket(req.ActionID, resp)
	return resp
}

func toolDecisionReceipt(req ToolCallRequest, decision, reason string, decidedAt time.Time) (statestore.ApprovalEnvelope, error) {
	receiptID := newReceiptID()
	expires := req.expires
	if expires.IsZero() {
		expires = decidedAt.Add(config.DefaultOperatorApproval)
	}
	quorumGot := 0
	if decision == "approve" || decision == "policy_approve" {
		quorumGot = 1
	}
	envelope := statestore.ApprovalEnvelope{
		ReceiptID: receiptID, RunID: req.RunID, ActionID: req.ActionID,
		Pipeline: "tool-gate", Step: req.Tool, DecidedAt: decidedAt,
		Decision: decision, OperatorID: req.approverID, PayloadHash: req.argsHash,
		QuorumN: 1, QuorumGot: quorumGot, Policy: reason, PolicyHash: req.policyHash,
		BindingHash: req.bindingHash, ExpiresAt: expires, Lifecycle: "decided",
	}
	return envelope, sealApprovalEnvelope(&envelope)
}

// toolRefusalReceipt seals the receipt of a request the gate refused outside a
// decision on a bound call: one it could not read or would not accept, or a
// consume it would not grant. No operator decided it and nothing was released
// (operator 0, quorum 0 of 1). The policy is the reason, and lifecycle
// "refused" sets it apart from the decision and consumption receipts.
func toolRefusalReceipt(e statestore.ApprovalEnvelope, reason string, at time.Time) (statestore.ApprovalEnvelope, error) {
	e.ReceiptID, e.Pipeline, e.DecidedAt, e.Decision = newReceiptID(), "tool-gate", at, "deny"
	e.OperatorID, e.QuorumN, e.QuorumGot, e.Policy, e.Lifecycle = 0, 1, 0, reason, "refused"
	if e.Step == "" {
		e.Step = "-"
	}
	if e.ExpiresAt.IsZero() {
		e.ExpiresAt = at
	}
	return e, sealApprovalEnvelope(&e)
}

// recordRefusal logs a refusal the gate made without a human and appends its
// receipt. The request is refused either way: a receipt that cannot be
// written is logged, never a reason to answer differently.
func (g *toolGate) recordRefusal(agent string, e statestore.ApprovalEnvelope, reason string) {
	log.Printf("[tool-gate] DENY %s (%s) agent=%q", orDash(e.Step), reason, agent)
	if state == nil {
		return
	}
	e, err := toolRefusalReceipt(e, reason, g.now())
	if err == nil {
		err = state.RecordApprovalV2(e)
	}
	if err != nil {
		log.Printf("[tool-gate] refusal receipt not written: %v", err)
	}
}

// recordRequestRefusal records a tool call the gate would not decide.
// actionID is the one the caller sent, kept only when it is valid; the agent
// is the caller token's name when a caller token was used.
func (g *toolGate) recordRequestRefusal(r *http.Request, req ToolCallRequest, actionID, payloadHash, msg string) {
	agent := req.Agent
	if c := gateCallerFrom(r.Context()); c != nil {
		agent = c.Name
	}
	if !validActionID(actionID) {
		actionID = ""
	}
	g.recordRefusal(agent, statestore.ApprovalEnvelope{
		ActionID: actionID, RunID: req.RunID, Step: req.Tool, PayloadHash: payloadHash,
		PolicyHash: req.policyHash, BindingHash: req.bindingHash, ExpiresAt: req.expires,
	}, "request refused — "+msg)
}

// refuseConsume records a consume the gate would not grant, bound to the
// action it named. A consume that names no stored action has nothing to bind
// and is only answered.
func (g *toolGate) refuseConsume(id, why string) {
	if state == nil {
		return
	}
	a, err := state.ToolAction(id)
	if err != nil {
		return
	}
	g.recordRefusal(a.Agent, statestore.ApprovalEnvelope{
		ActionID: a.ActionID, RunID: a.RunID, Step: a.Tool, PayloadHash: a.ArgsHash,
		PolicyHash: a.PolicyHash, BindingHash: a.BindingHash, ExpiresAt: a.ExpiresAt,
	}, "permit not consumed — "+why)
}

func toolConsumptionReceipt(a statestore.ToolAction, at time.Time) (statestore.ApprovalEnvelope, error) {
	e := statestore.ApprovalEnvelope{
		ReceiptID: newReceiptID(),
		RunID:     a.RunID, ActionID: a.ActionID, Pipeline: "tool-gate", Step: a.Tool,
		DecidedAt: at, Decision: "consume", PayloadHash: a.ArgsHash,
		QuorumN: 1, QuorumGot: 1, Policy: "permit-consume", PolicyHash: a.PolicyHash,
		BindingHash: a.BindingHash, ExpiresAt: a.ExpiresAt, Lifecycle: "consumed",
	}
	return e, sealApprovalEnvelope(&e)
}

func writeToolDecision(w http.ResponseWriter, code int, resp ToolCallResponse) {
	if resp.unavailable {
		code = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(resp)
}

func prettyArgs(args map[string]interface{}) string {
	if len(args) == 0 {
		return "(none)"
	}
	b, err := json.MarshalIndent(args, "       ", "  ")
	if err != nil {
		return fmt.Sprintf("%v", args)
	}
	return string(b)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
