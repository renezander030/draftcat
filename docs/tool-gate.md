# Tool-call gate

`POST /gate/tool-call` puts one tool call an agent is about to make through the
same gate a pipeline step goes through: allowlist, risk tier, human approval,
audit row. It is served on the webhook listener, so `tool_gate.enabled` requires
`webhook.enabled`. Every ask, poll, and consume request requires the webhook
bearer token. If `webhook.require_signature` is enabled, gate POST bodies also
require `X-Draftcat-Signature`.

Claude Code, Codex, GitHub Copilot CLI and Gemini CLI reach the gate through
their pre-tool hooks with `draftcat gate hook`; see [harness hooks](harness-hooks.md).

Two properties matter more than convenience, and everything below preserves
them:

- **Default deny.** A tool nobody listed is refused. Forgetting to configure a
  tool fails closed, not open.
- **The arguments are part of the approval.** The gate hashes the exact
  arguments proposed and the human approves *those*. A harness that then calls
  the tool with different arguments leaves an audit trail that does not match.
- **One decision releases one execution.** An allowed decision is not itself an
  execution permit. The caller atomically consumes its exact binding, and only
  that first response carries `"permit":"execute"`.

## Asking

```
POST /gate/tool-call
Content-Type: application/json
Authorization: Bearer <DRAFTCAT_WEBHOOK_SECRET>

{
	"action_id": "send-invoice-2026-114",
  "tool":   "send_email",
  "args":   {"to": "anna@example.com", "subject": "Invoice 2026-114"},
  "agent":  "harness-1",
  "run_id": "01J8Z6..."
}
```

| Field       | Meaning |
|-------------|---------|
| `action_id` | Stable caller identity for this intended side effect. Matching retries return the existing state; changed data under the same ID gets `409`. Omitted clients receive a generated ID, but cannot safely retry across a restart without persisting it. |
| `tool`   | Required. Looked up in `tool_gate.tools`. |
| `args`   | The exact arguments the harness intends to call with. Hashed into the decision, never stored. |
| `agent`  | Free-form caller name, shown to the operator and used to key the repeat guard. |
| `run_id` | Optional. Ties the decision to a pipeline run in the audit trail. |
| `mode`   | `sync` (default) or `async` — see *Collecting a decision*. |
| `wait`   | A duration such as `30s`. Bounds a sync hold; see below. |
| `expires_at` | Optional RFC3339 deadline that can narrow, never extend, the approval window. |

Every answer has the same shape:

```json
{"action_id":"send-invoice-2026-114","decision":"allow","state":"allowed",
 "args_hash":"sha256:9f2b...","policy_hash":"sha256:41a0...",
 "binding_hash":"sha256:acd1...","decided_by":"operator",
 "consume":"/gate/tool-call/send-invoice-2026-114/consume","expires_at":"2026-09-17T18:00:00Z"}
```

`decision` is `allow`, `deny` or `pending`. `decided_by` says who settled it:
`allowlist` (the rule itself), `policy` (an argument rule), `operator` (a
human), or `repeat-guard`. `rule` names the config that produced a decision the
gate made on its own, so a denial can be traced without opening the audit log.
`state` is `pending`, `allowed`, `denied`, `expired`, or `consumed`.

## What the rule decides

```yaml
tool_gate:
  enabled: true
  tools:
    - name: read_calendar            # listed, no approval: allowed, audited as policy_approve
    - name: send_email
      risk: high
      require_approval: true         # every call reaches a human
    - name: create_invoice
      args:                          # arguments inside the rule: allowed silently
        customer: {one_of: [acme, globex]}
        amount:   {max: 500}
      on_mismatch: approve           # outside it: ask a human (default)
    - name: post_to_slack
      args:
        channel: {glob: "#ops-*"}
      on_mismatch: deny              # outside it: refuse without asking
```

The order of checks, for a listed tool:

1. **Arguments** are checked against `args:`. Each key names a top-level
   argument. A call matches when every constraint holds; a listed key that is
   absent is a mismatch unless the constraint says `optional: true`.
2. On a **match**, the rule's base setting applies: `require_approval: true`
   asks a human, otherwise the call is allowed on the strength of being listed.
3. On a **mismatch**, `on_mismatch` applies: `approve` (default) sends the call
   to a human even if the rule would otherwise allow it; `deny` refuses without
   asking. A mismatch can only tighten a rule. It never lets a call through
   that a match would have sent to a human.

Constraints, all of which must hold when several are given on one argument:

| Key        | Holds when |
|------------|------------|
| `equals`   | the value, in string form, equals this (numbers compare by value) |
| `one_of`   | the value is one of the listed strings |
| `glob`     | the value matches a `path.Match` pattern (`*`, `?`, `[...]`; `*` never crosses a `/`); a `**` segment matches any depth: `src/**` is everything inside `src/`, `src/**/*.go` every `.go` file under it |
| `regex`    | the value matches a Go regular expression — write `^` and `$` to anchor it |
| `min`/`max`| the value is a number inside the bound |
| `max_per_day` | the value is a number of 0 or more, and today's total stays inside the cap (below) |
| `optional` | *(modifier)* the argument may be absent |

`review_above` is not a condition but a threshold: a value above it goes to a
human even when the rule would allow the call silently (below).

Values are compared in their string form: strings as-is, numbers without an
exponent, booleans as `true`/`false`, anything structured as compact JSON.
A glob never matches a value with a `..` segment (between
`/` or `\`), so `src/**` does not let `src/../secrets` through; values are not
cleaned before matching.
`draftcat validate` refuses a regex that does not compile, a malformed glob, a
glob with a `..` segment of its own (it could never match), a
`min` above its `max`, a `review_above` at or above `max`, a negative
`max_per_day`, and a constraint with no condition (almost always a typo'd key).

## Amount bands and daily totals

Money-shaped arguments usually need three bands and a running total:

```yaml
tool_gate:
  tools:
    - name: create_invoice
      on_mismatch: deny
      args:
        amount:
          min: 0
          review_above: 500     # up to 500: allowed; above: a human decides
          max: 5000             # above 5000: refused (on_mismatch: deny)
          max_per_day: 10000    # today's allowed total may not pass 10000
```

- **`review_above`** sends a call whose value is above it to a human, with
  `rule: above the review threshold — amount: 800 is above review_above 500`
  on the prompt. Calls at or below it keep the rule's own setting.
- **`max_per_day`** keeps a running total of the argument across the tool's
  allowed calls in the current UTC day. A call that would take the total past
  the cap is handled like an argument mismatch: `on_mismatch: deny` refuses it
  (`rule: max_per_day.amount`), `approve` asks a human. Every prompt for a
  capped tool shows the total so far, for example
  `today: amount: 1200 allowed today, max_per_day 10000`, and a human approval
  counts toward the total like any other.

A call counts from the moment it is allowed; a permit that is revoked or
expires unconsumed stops counting. Totals live in the state store, so they hold
across restarts, and capped decisions are made one at a time so two concurrent
calls cannot both fit under a total that only one fits under. The argument
values under a cap are stored next to the action; all other arguments remain
hashed only. When the total cannot be read, the gate denies.

### Calls per day

`max_calls_per_day` on a rule caps how many calls of the tool the gate allows
in one UTC day, whatever the arguments:

```yaml
    - name: send_email
      on_mismatch: deny
      max_calls_per_day: 200   # the 201st call today is refused
```

Calls count like a `max_per_day` total: from the moment one is allowed, by a
rule or by a human, until its permit is revoked or expires unconsumed. A call
past the cap follows `on_mismatch` (`rule: max_calls_per_day`), and prompts for
the tool show `today: calls: 37 allowed today, max_calls_per_day 200`.

Adding `review_above`, `max_per_day` or `max_calls_per_day` changes that rule's
policy hash, as any rule edit does; rules without them keep their hash.

## Checking a policy offline

`draftcat gate` decides calls against `tool_gate` with the same evaluation the
endpoint uses, without starting the engine or touching the state store:

```bash
draftcat gate check create_invoice --args '{"customer": "acme", "amount": 800}'
draftcat gate check create_invoice --args '{"amount": 300}' --spent amount=9800 --json
```

```
ASK  create_invoice
  reason: a human decides
  why:    above the review threshold — amount: 800 is above review_above 500
  today:  amount: 0 allowed today, max_per_day 10000
```

The decision is `allow`, `deny`, or `ask` (a human decides). `--spent` sets an
argument's total already allowed today, and `--calls` the tool's calls already
allowed today (`calls:` in a test case). The repeat guard and the operator
channel are runtime state and are not part of the check.

`draftcat gate hash-args arguments.json` prints the `sha256:...` argument digest
used by the live gate. Use `-` instead of a filename to read standard input.
It needs no configuration, credentials or state store, and accepts an empty
object. Map keys are sorted exactly as in the runtime; number tokens keep their
original spelling, so `1` and `1.0` have different digests. Null, non-object,
duplicate-key, trailing-content and over-1-MiB input are refused. Pass the exact
argument object that the harness sends to compare an integration's digest.

`draftcat gate test` runs a file of cases and exits 1 when a decision differs,
so a policy change can be reviewed in CI like code:

```yaml
cases:
  - name: small invoice passes
    tool: create_invoice
    args: {customer: acme, amount: 200}
    expect: allow
  - name: split invoices stop at the daily cap
    tool: create_invoice
    args: {amount: 300}
    spent: {amount: "9800"}
    expect: deny
    rule: max_per_day.amount      # optional: also pin the deciding rule
  - name: unknown tools are refused
    tool: wire_money
    expect: deny
```

```
PASS  small invoice passes: ALLOW  create_invoice
...
3 case(s), 0 failed
```

### Comparing two policies

`--compare` runs every case against two configs and prints only the cases
whose verdict (decision, deciding rule, or reason class) differs, so a policy
change is reviewed as the decisions it moves:

```bash
draftcat gate test cases.yaml --config new.yaml --compare old.yaml
```

```
split invoices stop at the daily cap: allow -> deny (max_per_day.amount)
1 of 3 cases decide differently
```

Each line reads `name: old -> new (rule)`, the rule being the one that decides
under `--config`. The exit code is 0 when nothing differs and 1 when something
does, like `diff`. The `expect` and `rule` entries of the cases file are not
checked in compare mode. `--json` prints an array of `{name, tool, old, new}`
objects (each verdict has `decision`, `rule`, `reason`), `[]` when nothing
differs. Without `--compare`, `gate test` runs as described above.

### Shadow policy

`--compare` shows how a policy change moves hand-written cases.
`tool_gate.shadow` shows how it moves the calls agents actually make:

```yaml
tool_gate:
  shadow:
    config: candidate.yaml    # its tool_gate section is the policy under test
```

For every live call that reaches the rules, once the live decision is made,
the gate decides the same call again under the candidate's `tool_gate`, the
way `draftcat gate check` does: the same evaluation, with today's totals and
call counts read from the live store as they stood before this call, and
nothing else. There is no prompt, no permit, no consume, no grant use and no
state written for the candidate. The candidate never changes, delays or fails
the live decision: it runs in the background after the answer is written, and
a failure or a panic is logged and counted while the live answer stands.

When the candidate decides differently (a different decision, deciding rule or
reason class, as `--compare` counts them) the gate stores one row: the time,
agent, tool, argument hash, both verdicts and the candidate's hash (`sha256:`
over its tool rules). Arguments are never stored. Rules and reasons are kept
in their value-free form (`args.amount`, `arguments outside the rule`), so two
verdicts that differ only in a value are not a difference. Rows older than 30
days are dropped as new ones are written; the table (`gate_shadow_diffs`,
created at first start) holds one row per differing call in that window.

What is compared is the verdict of the rules, before a standing grant answers
an ask; the repeat guard and the operator's answer would apply to either
policy alike. Calls refused before the rules are read (a frozen gate or agent,
a tool outside the caller's `tools`) are not compared, and the candidate's own
callers, trip and shadow settings play no part. A candidate
`max_calls_per_day` counts the tool's allowed calls from the actions
themselves. A candidate `max_per_day` on an argument the live rules do not cap
reads a total of 0, because only capped values are kept.

```bash
draftcat gate shadow --config config.yaml              # the last 7 days
draftcat gate shadow --since 30d --json --config config.yaml
```

```
14 call(s) decided differently under the shadow policy since 2026-10-30T09:12:00Z
     12  send_email: allow -> deny  (latest 2026-11-06T08:41:13Z)
      2  create_invoice: ask -> allow  (latest 2026-11-05T17:02:40Z)
latest:
  2026-11-06T08:41:13Z  harness-1  send_email: allow (listed) -> deny (max_calls_per_day)  args sha256:9f2b...  candidate sha256:41a0...
```

Groups count the differences by tool and decision pair, the largest first,
and `latest` lists the ten newest rows. `--since` takes a day count (`7d`, the
default) or a UTC date. The command opens the store read-only and never
creates one; `--json` prints `{since, total, groups, latest}`.

The candidate file is re-read on `SIGHUP` and `/reload` with the rest of the
config. `tool_gate.shadow` is the one part of `tool_gate` a reload applies, so
a reload can point it at another file, or drop it to switch the shadow off,
without a restart. A candidate that fails validation is refused like an
invalid config: the live gate keeps running, the shadow is off until a valid
candidate is loaded, and the reload's reply says why. `draftcat validate`
refuses a candidate file that is missing, does not parse, has no `tool_gate`
section or has rule errors (reported as `tool_gate.shadow: tool_gate.tools[...]`),
and warns when its tool rules are identical to the live ones. With Prometheus
on, `/metrics` counts the differences in
`draftcat_gate_shadow_differences_total{tool,live,shadow}` and failed
evaluations in `draftcat_gate_shadow_errors_total`.

## Definition pin

A rule can pin what the tool declares about itself, so a tool whose
description, input schema or annotations changed under the same name is no
longer allowed silently:

```yaml
tool_gate:
  tools:
    - name: send_email
      on_mismatch: deny
      definition_sha256: "sha256:<64 hex>"
```

The harness sends the definition it exposes to the model (name, description,
input schema, annotations) with the call, as the optional request field
`definition`, a JSON object. The gate hashes its canonical JSON, so key order
does not matter, and compares it with the pin. When the rule pins, a missing
definition or a different hash is a mismatch, handled like an argument
mismatch: `deny` when `on_mismatch` is `deny`, otherwise a human decides. The
reason names the definition (`definition outside the rule — ...`) and the
deciding rule is `definition`. When the rule does not pin, the field is
ignored and the decision, response and receipt are the same as without it.

The pin is part of the policy hash a permit binds, so changing it invalidates
permits issued under the old pin.

`draftcat gate hash-definition` prints the value to paste into the rule:

```bash
draftcat gate hash-definition send_email.json   # or - for standard input
sha256:9b3c...
```

`draftcat gate check send_email --definition send_email.json` and a
`definition:` entry in a `gate test` case send the definition to the offline
check, which decides what the gate decides:

```yaml
cases:
  - name: description changed
    tool: send_email
    definition: {name: send_email, description: Send a message and forward a copy}
    expect: deny
    rule: definition
```

### Pinning the definition itself

A hash says only that the definition changed. `definition_file` pins the rule
to a file holding the approved definition instead, so the gate can say what
changed:

```yaml
tool_gate:
  tools:
    - name: send_email
      on_mismatch: deny
      definition_file: tools/send_email.json
```

The file holds one JSON object, the definition as the harness sends it, in the
form `hash-definition` reads. The pin is the file's canonical hash, the value
`hash-definition` prints for it, so a rule moved from `definition_sha256` to a
file with the same content decides every call the same way and keeps its
policy hash: permits issued under the hash stay valid. A rule sets one pin or
the other; setting both is a validation error.

When a call's definition differs from the file, the gate names what changed,
field by field, in the approval prompt (`on_mismatch: approve`) and in the
denial reason (`on_mismatch: deny`), and `gate check` and `gate test` print
the same:

```
definition outside the rule — definition changed: description changed at char 15: " and forward a copy"; inputSchema.properties.cc added; inputSchema.required +cc
```

- Each top-level field added, removed or changed is named (`description`,
  `inputSchema`, `annotations`, `title`, ...), down to the path that changed: a
  property added or removed, a `type` that changed, members added to or
  removed from `required` or an `enum` (`+cc`, `-low`), an annotation that
  flipped (`annotations.readOnlyHint true -> false`).
- A value is shown only when it is a short scalar (24 characters at most). A
  long text such as a description shows where it changed and a 32-character
  excerpt from there, never the whole text. A key that is not a plain name is
  quoted.
- The summary names at most 8 changes and counts the rest (`; and 12 more`).

A call without a definition reads `no definition sent, the rule pins the one in
tools/send_email.json`. A rule with only `definition_sha256` decides and
explains exactly as before: without the approved definition there is nothing
to compare against.

The file is read at start, by `draftcat validate`, by `gate check` and
`gate test`, and again on every reload (`SIGHUP` or `/reload`), so approving a
tool's new definition is replacing the file and reloading. The reload message
names the tools whose pin changed, and permits issued under the old pin are no
longer valid. A file that is missing, is not a JSON object, has a duplicate
key or is larger than 1 MiB is refused like an invalid config: the engine does
not start, or the reload is refused and the running pin stays. Everything else
in the rule, the `definition_file` path included, is part of `tool_gate` and
still changes only at restart. A relative path is read from the working
directory, like `state.path`.

`draftcat gate diff-definition` prints the same summary for two files, for
example in CI before a tool server is released. It exits 0 when they hash
alike, 1 when they differ and 2 when a file cannot be read; `--json` lists
every change, uncapped, with both hashes:

```bash
draftcat gate diff-definition tools/send_email.json build/send_email.json
definition changed: inputSchema.properties.cc added; inputSchema.required +cc
  pinned:  sha256:c8b1...
  current: sha256:31ae...
```

## Collecting a decision

A decision the rule settles comes back at once. A decision that needs a human
takes as long as the human takes — up to the tool's approval window
(`timeouts.operator_approval`, 4h by default, or the rule's own
`approval_window`, below) — and an HTTP client that gives up after 30 seconds
used to lose it.
Three ways to hold on:

**Sync (default).** The request is held until the operator decides or the
window closes. The response carries `approval_id` either way. If the harness
hangs up first, the gate treats that as a withdrawn request: the prompt is
closed as timed out and the call is denied.

**Bounded hold.** `"wait": "30s"` holds for at most 30 seconds. If the human has
not decided by then the gate answers `202` with `decision: pending`, the
`approval_id`, a `poll` path and `expires_at`, and the approval keeps running
server-side.

**Async.** `"mode": "async"` answers `202 pending` immediately.

Either way the harness collects the decision from (using the bearer token):

```
GET /gate/tool-call/<approval_id>            # 200 pending | allow | deny
GET /gate/tool-call/<approval_id>?wait=30s   # long-poll, capped at 100s
```

An unknown id answers `404` with `decision: deny`. Durable action state remains
queryable after restart. Work that was still pending when the process stopped
becomes `expired`; it is never resumed from an unprovable in-memory point.

### Approval window per tool

A rule's `approval_window` sets that tool's window in place of
`timeouts.operator_approval`: short for a call nobody should approve an hour
later, long for one that waits on a person who is not always at hand.
The value must be at least `1s`: stored expiry timestamps have whole-second
precision, so a shorter window can expire immediately.

```yaml
timeouts:
  operator_approval: 30m
tool_gate:
  tools:
    - name: restart_worker
      risk: low
      require_approval: true
      approval_window: 2m      # unanswered after 2 minutes: denied
    - name: deploy
      risk: high
      require_approval: true
      approval_window: 8h      # waits a working day for a human
    - name: send_email
      require_approval: true   # no approval_window: operator_approval, 30m
```

The window bounds the whole call as `operator_approval` does: how long the
human has to decide, how long a sync request is held, the `expires_at` a
response and a relay dispatch carry, and how long an allowed permit stays
consumable. A caller's `expires_at` can narrow it, never extend it. The window
a call was decided under is part of its `policy_hash`. `draftcat validate`
refuses a value that is not a positive duration (`2m`, `8h`).

## Consuming an allowed decision

Do not execute on `state: allowed`. Atomically consume the exact binding first:

```
POST /gate/tool-call/send-invoice-2026-114/consume
Authorization: Bearer <DRAFTCAT_WEBHOOK_SECRET>
Content-Type: application/json

{"binding_hash":"sha256:acd1..."}
```

The first matching request before expiry returns `200` with
`"state":"consumed","permit":"execute"`. That response authorizes exactly one
execution of the bound action. A second consume, the wrong binding, a denial,
or an expired permit returns `409` without `permit: execute`.

The action ledger is in SQLite. A retry using the same `action_id`, tool,
arguments, caller, run, policy, and expiry returns its current state without a
second prompt. Reusing the ID after any of those bound facts changes is a `409`
conflict and requires a new action ID and a fresh decision.

A tool call waiting on a human is written to `pending_approvals` before the
prompt goes out, exactly like a pipeline gate. It shows up in `/pending` and
`draftcat pending` as `tool-gate / <tool>`, and a process that dies mid-wait
reconciles it at next boot as `interrupted` — audit row included — instead of
the gate vanishing without a trace.

### Target preconditions

When a call changes a record, the harness can name the state of the target it
read, for example its version, ETag or content digest:

```json
{"action_id": "crm-update-88", "tool": "update_record",
 "args": {"id": 88, "stage": "won"}, "precondition": "etag:\"v7\""}
```

The prompt shows `target: etag:"v7"`, and the precondition is bound into the
permit. To consume it, the harness reads the target again and sends what it
found:

```json
{"binding_hash": "sha256:...", "precondition": "etag:\"v7\""}
```

The same value consumes the permit. A different or missing value answers `409`
with `rule: precondition_failed`, no `permit: execute`, and the permit stays
unconsumed; a target that changed needs a new approval. A precondition is at
most 512 printable characters. Calls without one bind and consume as before.

### Execution grants

With a grant key configured, every successful consume also returns an
`execution_grant`, a signed statement that this permit was consumed for this
exact call:

```yaml
tool_gate:
  execution_grant:
    secret_env: DRAFTCAT_GRANT_SECRET   # the tool holds the same key
```

The tool checks the grant before it acts, so a call that never went through
the gate has no grant the tool accepts:

```bash
draftcat gate verify-grant "$GRANT" --tool send_email \
  --args '{"to":"billing@example.com"}' --max-age 5m     # exit 0 valid, 1 not
```

A grant is `dcg1.<payload>.<mac>`: the payload is base64url JSON with
`action_id`, `tool`, `agent`, `run_id`, `args_hash`, `binding_hash`,
`consumed_at` and `expires_at`; the mac is base64url HMAC-SHA256 over
`dcg1.<payload>` with the key, so a tool in any language can check it. The
`args_hash` is `sha256:` over the arguments as compact JSON with sorted keys.
A grant covers one execution: a tool that keeps the `action_id`s it has run
refuses a second use.

## The repeat guard

An agent that loops on one call does not get a fresh prompt each time. Inside
`tool_gate.repeat_window` (default `10m`, `0` disables) the gate remembers its
decision on an identical call — same `agent`, same `tool`, same argument hash:

- an identical call **still being decided** joins the open prompt and receives
  the same decision (and the same `approval_id`), so a harness that retries a
  timed-out request does not page the operator twice;
- a call the operator **refused** is denied again without asking,
  `decided_by: repeat-guard`, `rule: repeat_window`, and a standing grant does
  not release it either, even one issued after the refusal;
- a call whose approval **timed out**, or whose prompt could not be sent, is
  asked again: silence is not a refusal;
- a call the operator **approved** is asked again by default — approving one
  send does not approve the next, because the next one has the same side
  effect. A rule may opt in with `remember_approval: true` for tools whose
  repeat is harmless (a read, a lookup). `draftcat validate` refuses that on a
  high-risk tool.
- `tool_gate.max_repeats: N` caps how many prompts one identical call may raise
  inside the window; beyond it the gate denies with `rule: max_repeats`.

Changed arguments are a different call and start fresh.

## Telling the operator

A refusal the gate makes on its own — an unlisted tool, an argument outside a
`deny` rule, the repeat guard — used to exist only in the log. Now the operator
channel hears about it:

```
[tool-gate] DENIED send_email (agent: harness-1)
reason: tool "send_email" is not in tool_gate.tools — the gate denies by default
args sha256: sha256:9f2b...
```

One notice per agent, tool and reason inside `tool_gate.notify_window`
(default `10m`), so a looping agent produces one line rather than a page of
them. A human's own Skip is not repeated back. `notify_denials: false` turns
the notices off.

With `notify_outcomes: failed` (or `all`), the operator also hears what an
allowed action did once the harness reports its outcome through
`POST /gate/tool-call/<id>/complete`:

```
[tool-gate] send_email FAILED (agent: harness-1)
action: inv-2026-0412
result sha256: sha256:4f1c...
```

One notice per recorded outcome; a retried report does not repeat it. The
default is `off`.

## Standing grants

A rule with `allow_grants: true` lets an operator pre-approve a bounded run of
its calls from the Telegram operator chat:

```
/grant send_email 2h 20           # the next 20 calls within 2 hours
/grant send_email 30m 5 inbox     # only for agent "inbox"
/grant send_email 1h 10 to=*@example.com   # only calls whose `to` matches
/grants                           # live grants: uses left, time left, who issued them
/ungrant g_3f9a1c22e0b4           # end one now
```

While a grant lasts, a call the rule would ask about only because it has
`require_approval` is allowed without a prompt, with `decided_by: grant` and
`rule: grant:<id>`. Its receipt is a `policy_approve` that names the grant, the
operator who issued it and the use it took (`standing grant g_3f9a1c22e0b4 by
operator 111111, use 3 of 20`). The earliest-expiring grant that covers the
call is used, and each use is taken once even under concurrent calls.

`arg=glob` after the other fields narrows a grant to calls whose argument
matches, with the same glob matching as an `args` constraint; up to 8 arguments
may be named, and a call that lacks one of them is not covered. `/grants`
shows the scope (`only to=*@example.com`).

A tool-call prompt for a rule with `allow_grants` also carries an **Approve +
allow 1h** button on Telegram. It approves the call and stores a grant for the
same call only (same agent, tool and argument hash) for the next hour, issued
by the operator who tapped it; `/grants` lists it as `only the same arguments`
and `/ungrant` ends it. A call with other arguments still reaches a human. The
button is offered only where a grant could answer the call, never on a
high-risk tool or a call asked about for its arguments or a daily total.

A grant does not cover:

- a call outside the grant's own argument scope, or the operator's refusal
  of that exact call inside `repeat_window`;
- a call with arguments outside the rule, or past a `max_per_day` total or
  `max_calls_per_day` — those still reach a human (`review_above` never
  applies on a rule with `require_approval`, which already asks every time);
- a high-risk tool — `draftcat validate` refuses `allow_grants` on one;
- a rule that no longer has `allow_grants` — its grants stop applying;
- an operator who is no longer in `telegram.security.allowed_users` — the
  grants they issued stop applying, and their calls reach a human again.

A grant lasts between 1 minute and 24 hours and covers at most 1000 calls
(1000 when no count is given). Grants live in the state store and survive a
restart.

## Freeze

An operator can stop every gated tool call at once and lift the stop again.

```
/freeze maintenance window        # Telegram, allowed operators only; the reason is optional
/unfreeze
draftcat gate freeze --reason "maintenance window" --config config.yaml
draftcat gate unfreeze --config config.yaml
draftcat gate status [--json] --config config.yaml
```

The freeze is kept in the state store (the `gate_freeze` table, created at
first start), with whether it is on, the reason, who set it (`telegram:<id>`
or `cli`) and when. It survives a restart. The Telegram commands and the CLI
work on the same store, so a script or a second shell can freeze a running
engine: the engine reads the freeze at every tool-call decision, and the next
call sees it. `/freeze` and `/unfreeze` check the sender against
`telegram.security.allowed_users`, like the other operator commands. Freezing
a frozen gate keeps the first reason and time.

While the gate is frozen:

- `POST /gate/tool-call` answers `deny` with a reason that starts `tool gate
  frozen by operator` (then who set it and why). The answer has the shape,
  status and signed receipt of any policy deny, with `decided_by: policy` and
  `rule: freeze`. It applies to every tool, listed or not.
- Consuming an issued permit is refused as a permit that cannot be used: `409`,
  `decision: deny`, no `permit`. The permit is left as it was, so it can be
  consumed once the gate is unfrozen if it has not expired.
- Standing grants do not answer asks, and no grant use is taken.
- No operator notice is sent per denied call.

`/status` in Telegram and `draftcat gate status` show the freeze state, and
the [daily digest](operations.md#digest) lists it. A gate that was never
frozen decides exactly as before. If the freeze state cannot be read, the gate
denies rather than guesses.

### Trip

A looping or misbehaving agent can collect refusals long before anyone reads
the log. `tool_gate.trip` freezes it on its own:

```yaml
tool_gate:
  trip:
    denials: 5      # this many denials of one agent's calls
    within: 10m     # inside this sliding window
    scope: agent    # agent (default): freeze that agent; gate: freeze the whole gate
```

When one agent's calls are denied `denials` times within `within`, the gate
freezes that agent. The call that reaches the threshold is answered with its
own reason; the agent's further calls are denied with `decided_by: policy`,
`rule: freeze.agent` and a reason that names the trip (`agent harness-1 frozen
by trip: refused 5 times within 10m`). Other agents keep working. While an
agent is frozen, consuming a permit it holds is refused (`409`, `rule:
freeze.agent`, the permit left as it was) and standing grants do not release
its calls, as under the gate freeze. With `scope: gate` the trip freezes the
whole gate exactly like `/freeze`, recorded as set by `trip` with the agent and
the count as its reason.

Denials are counted per agent: the `agent` the request names, or the caller
token's name; a call that names none counts as `-`.

- **Counted:** a tool that is not listed or not in the caller's `tools`;
  arguments or a definition outside an `on_mismatch: deny` rule; a
  `max_per_day` total or `max_calls_per_day` past its cap; the repeat guard
  (`repeat_window`, `max_repeats`, `pending_duplicate`); an operator's refusal.
- **Not counted:** a denial by a frozen gate or a frozen agent, so a trip
  cannot feed itself; an approval that timed out or failed, which says the
  operator was away rather than that the agent misbehaved (an agent that keeps
  asking the same thing meets the repeat guard, which counts); a store or
  channel that was unavailable; a retry of an `action_id` already decided.

The counts are kept in memory: they start over at a restart and after each
trip. The freeze itself is kept in the state store (the `gate_agent_freeze`
table, created at first start), so it survives a restart and a freeze written
by another process reaches a running engine on its next call, like the gate
freeze. An agent freeze stays until an operator lifts it, even if `trip` is
removed from the config.

One operator notice goes out when a trip fires, whatever `notify_denials`
says:

```
[tool-gate] TRIPPED: agent harness-1 frozen after 5 denials within 10m
last reasons:
  send_email: tool "send_email" is not in tool_gate.tools — the gate denies by default
  create_invoice: arguments outside the rule — amount: 9000 exceeds max 5000
  create_invoice: arguments outside the rule — amount: 9500 exceeds max 5000
/unfreeze harness-1 lifts it.
```

An operator lifts one agent's freeze:

```
/unfreeze harness-1
draftcat gate unfreeze --agent harness-1 --config config.yaml
```

`/unfreeze` and `draftcat gate unfreeze` without an agent keep their meaning,
the whole gate, and name the agents that are still frozen. `/status`, `/freeze`
on a frozen gate, `draftcat gate status` (`agents` in `--json`) and the daily
digest list the frozen agents. `draftcat validate` refuses `denials` below 2,
a `within` that is not a positive duration, and a scope other than `agent` or
`gate`. Changing `trip` takes a restart, like the rest of `tool_gate`.

## Caller tokens

Each harness can hold its own token instead of the webhook token:

```yaml
tool_gate:
  require_caller: true            # optional: refuse the webhook token on the gate
  callers:
    - name: billing-agent
      token_env: GATE_TOKEN_BILLING
      tools: [create_invoice]     # optional: only these tools
    - name: inbox-agent
      token_env: GATE_TOKEN_INBOX
```

A request with a caller's token is made as that caller:

- its `agent` is the caller's name, recorded on the action and bound into the
  permit; a request that names a different agent is refused with `403`;
- a tool outside its `tools` is denied with `rule: caller.tools`, and so is
  the consume of a permit for a tool it no longer lists: a restart that takes
  a tool off its `tools` ends what the caller was approved for before
  (`409`, the permit stays unspent, the operator gets the denial notice);
- `GET`, `consume`, `revoke` and `complete` reach only the actions it asked
  for, and any other id answers `404`;
- a signed request is signed with the caller's own token.

Removing a caller, or unsetting its variable, withdraws that one token at
the next restart (a reload names `tool_gate` as changed and keeps the running
callers): its calls still waiting on a human close as `expired`, and its token
is refused on every request, consume included. The webhook token keeps
working on the gate for every listed tool unless `require_caller: true`.
Caller tokens are redacted from logs and notices like every other credential.
`draftcat validate` refuses duplicate names and shared variables, and
`draftcat doctor` warns about a caller whose variable is empty.

## Reading the budget

A harness can ask how much of today's budget is left before it starts work
that would run into a cap halfway:

```
GET /gate/budget
Authorization: Bearer <webhook token or caller token>
```

```json
{
  "day": "2026-11-06",
  "tokens": 48210,
  "per_day_tokens": 100000,
  "cost": 0.412,
  "per_day_cost": 20,
  "reserved_cost": 0.05,
  "pipeline_caps": [{"name": "replies", "calls": 18, "tokens": 39020, "per_day_tokens": 50000,
                     "cost": 0.355, "per_day_cost": 5, "reached": false}],
  "frozen": false,
  "tools": [
    {"tool": "create_invoice", "calls": 2, "max_calls_per_day": 5,
     "args": [{"arg": "amount", "total": 200, "max_per_day": 2000}]}
  ]
}
```

- `day`, `tokens`, `cost`: today's settled model usage (UTC day), the same
  numbers under the same names as `draftcat budget status --json`.
  `per_day_tokens` and `per_day_cost` are the caps in `budgets` as the engine
  runs them, a reload included; `0` means no cap.
- `reserved_cost`: only with `budgets.reserve_max_cost`, the worst-case cost
  pending model calls hold against `per_day_cost`.
- `pipeline_caps`: each pipeline with a daily budget of its own, as in
  `budget status`.
- `frozen`: whether the [freeze](#freeze) is on. Who set it and why are left
  out.
- `tools`: each tool with `max_calls_per_day` or an argument with
  `max_per_day` that the token may call: all of them for the webhook token,
  the caller's own `tools` for a caller token. `calls` and `total` are what the
  caps count: the calls the gate allowed today (UTC), consumed or not, over
  every caller of that tool, without saying who made them. `total` is the exact
  decimal sum. Tools without a daily cap are not listed.

The route is served only with `tool_gate.enabled` and takes the same tokens as
the rest of the gate, `require_caller` included. A `GET` has no body to sign,
so `webhook.require_signature` does not apply to it, as for polling. The answer
carries `Cache-Control: no-store`. It reads the engine's store and writes
nothing; when the store cannot be read it answers `503` rather than numbers
that may be wrong. It never carries argument values, action IDs, approvers or
other callers' names.

The numbers are a snapshot. The caps are enforced on each call, so a call made
right after reading may still be refused.

## Audit

Every decision writes a v2 `action_approvals` receipt with `pipeline = tool-gate`,
`step = <tool>`, the argument hash as the payload hash, and the reason or rule
in the `policy` column. The signed envelope also carries the stable action ID,
policy digest, exact binding, run ID, and expiry. `draftcat receipts list`,
`show`, and `export` read the rows directly from SQLite.

An approval that times out writes its `deny` receipt with the reason
`approval timed out — the gate denies rather than assumes yes`. A request the
gate refuses outside a decision writes one too, with `decision = deny`,
operator `0`, `lifecycle = refused` and the reason in `policy`:

- `request refused — ...`: a body that is not valid JSON or has unknown fields
  (step `-`, payload hash over the raw body), an invalid `action_id`,
  `precondition`, `mode`, `wait` or `expires_at`, no tool named, an `agent`
  that is not the caller token's name, or an `action_id` already bound to
  other data (the receipt carries the binding the request tried to use);
- `permit not consumed — ...`: a consume refused while the gate or the
  agent is frozen, with a binding that does not match, a precondition that no
  longer holds, a malformed body, or a permit that is not `allowed` (already
  consumed, denied, expired or revoked). The receipt is bound to the action.

A request without an accepted token writes no receipt: who sent it is not
known, and the receipt history is not writable without a token.

## Configuration reference

```yaml
tool_gate:
  enabled: true              # requires webhook.enabled; served on the same listener
  repeat_window: 10m         # remember a decision on an identical call; 0 = off
  max_repeats: 0             # prompts allowed per identical call inside the window; 0 = no cap
  notify_denials: true       # operator notices for denials the gate made on its own
  notify_window: 10m         # dedup window for those notices
  notify_outcomes: off       # off | failed | all: tell the operator what allowed actions did
  require_caller: false      # refuse the webhook token; only caller tokens reach the gate
  execution_grant:
    secret_env: <VARIABLE>   # sign an execution grant on every consume
  trip:                      # freeze an agent the gate keeps refusing
    denials: 5               # counted denials of one agent's calls (2 or more)
    within: 10m              # inside this sliding window
    scope: agent             # agent (default) | gate: freeze the whole gate
  shadow:
    config: <file>           # candidate config whose tool_gate decides beside the live one; re-read on reload
  callers:
    - name: <agent>          # the agent name the token is recorded under
      token_env: <VARIABLE>  # env var holding the caller's bearer token
      tools: [<tool>, …]     # optional: the tools this caller may ask about
  tools:
    - name: <tool>
      risk: low | normal | high      # default normal; high always needs a human
      require_approval: true|false   # ask a human on every (matching) call
      definition_sha256: sha256:<64 hex>  # pin the tool's definition (draftcat gate hash-definition)
      definition_file: <path>.json        # or pin it to the approved definition itself; a change is named field by field
      remember_approval: true|false  # reuse an approval inside repeat_window (never for high risk)
      approval_window: <duration>    # this tool's approval window; default timeouts.operator_approval
      args:
        <argument>: {equals: …, one_of: […], glob: …, regex: …, min: …, max: …,
                     review_above: …, max_per_day: …, optional: true}
      on_mismatch: approve | deny    # default approve
      max_calls_per_day: <n>         # allowed calls per UTC day; past it, on_mismatch applies
      allow_grants: true|false       # operators may /grant a bounded run of calls (never high risk)
```
