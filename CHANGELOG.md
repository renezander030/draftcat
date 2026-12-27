# Changelog

## 0.19.0 - 2026-12-27

- OAuth and Gmail failures preserve bounded provider diagnostics while redacting credentials; HTTP failures still leave saved credentials unchanged.

- Telegram checks retry delays against the remaining 30-second allowance before converting to a duration, preventing oversized values from wrapping into short waits.

- Workflow commits include only the selected definition file and leave unrelated staged changes intact; file names are treated as literal paths.

- Voice run triggers require a valid confirmation ID and preserve integer IDs exactly instead of converting them through floating point.

- Draft and send operations reject newline injection in recipient, subject and reply headers before contacting Gmail; body newlines remain supported.

- Gmail list, message and thread reads reject malformed and non-object JSON instead of returning empty or partial success.

- Gmail GET and POST requests have a 30-second deadline, limit responses to 4 MiB and report interrupted response reads.

- OAuth refresh and authorization validate replies before replacing saved credentials, including positive expiry and a nonempty access token.

- Telegram validates HTTP status, complete JSON and response reads, caps replies at 4 MiB and retains the polling cursor on failure.

- The Prometheus exporter reports an occupied port or invalid listen address at startup instead of reporting a listener that never opened. Closing it immediately after startup releases its port too; an exporter failure remains nonfatal to the engine.

## 0.18.0 - 2026-12-20

- `draftcat validate` checks `escalate_after` on approval steps: an unparsable or negative duration is an error, and a reminder at or past the gate's wait (or `escalate_to` without `escalate_after`) is a warning, since none of them would ever notify anyone.
- `escalate_after` on an approval step now sends its reminder: the gate re-notifies the operator channel, naming `escalate_to`, once that much of the wait has passed without a decision. The reminder was documented but never armed for pipeline approval steps.
- When the approvals open at the last shutdown cannot be read at start, the operator is told so, instead of the engine starting silently as if none had been open.
- `draftcat doctor` reports an approval list it cannot read as a warning, instead of passing over it as a store with no open gates.
- An approval wait cut short by the run's `timeouts.pipeline_total` now says so in the run error, instead of reading as an approval timeout, and `draftcat pending` shows the run's deadline as the gate's expiry. `draftcat validate` warns when `pipeline_total` is no longer than `operator_approval` for a pipeline with an approval step, since the steps before the approval use part of the run's time.
- A model reply the provider cut off at the token limit (`finish_reason` `length`, or `max_tokens`) fails the call with a clear truncation error instead of reaching the output schema. The partial JSON is not parsed and not asked for again under `output_retries`, since a retry with the same limit would be cut off again; the reply's usage is settled and counts in the step's tokens and cost. Raise the model's `max_tokens` or shorten the prompt.
- `draftcat gate hash-args arguments.json` prints the runtime's argument digest without config or credentials; `-` reads standard input, exact numbers are preserved, and malformed, ambiguous or oversized objects are refused.
- Long skip reasons stop at a complete UTF-8 character within the 500-byte limit, keeping signed notes intact through JSON export.
- Paid replies blocked by output policy retain their model, tokens and cost on the failed AI step's span, with blocked content withheld and no output retry.

## 0.17.0

- An operator's refusal of a call outranks a standing grant: an identical call (same agent, tool and arguments) the operator refused inside `repeat_window` is not released by a grant, even one issued after the refusal, and is answered with that refusal. Other calls under the grant are released as before.
- A call whose approval timed out, or whose prompt could not be delivered, is asked again when the agent retries it. Only an operator's refusal is repeated by the repeat guard inside `repeat_window`; silence is not a refusal. `max_repeats` still bounds how often one call is asked.
- Model calls resume by themselves once the usage ledger can be read again. A failed read of the state store blocked every model call until restart; now it blocks only while the read fails. Usage the ledger could not record, and invalid provider usage, still block until restart.
- Telegram calls that hit flood control (`429` with `retry_after`) wait the time Telegram names and are sent again, up to 30 seconds in all, so an approval prompt sent during a burst is delayed instead of failing the approval. A longer wait fails the call as before.
- An ai step with `output_schema` asks the model again under `output_retries` when the provider's reply carries no message (`choices` empty), instead of failing the run. The empty reply's usage is settled and counts in the step's tokens and cost; with `output_retries: 0` the step fails at once as before.
- Scope a standing grant to argument values: `/grant send_email 1h 10 to=*@example.com` releases only calls whose `to` matches the glob (the same matching as an `args` glob, up to 8 arguments); any other call of the tool still reaches a human and takes no use. `/grants` shows the scope. Before, a `key=value` field was read as the agent name.
- Approve a routine call and allow the same call again for an hour with one tap: a Telegram tool-call prompt for a rule with `allow_grants` carries an **Approve + allow 1h** button, which approves the call and stores a grant for the same agent, tool and arguments, issued by the operator who tapped it. `/grants` lists it and `/ungrant` ends it; other arguments still reach a human. The state store's `tool_grants` table gains the `arg_scope` and `args_hash` columns at first start.
- Mark a model that costs nothing per call with `free: true`: its calls keep running after a cost cap (`per_day_cost`, `per_pipeline_cost`, a pipeline's `per_day_cost`) is reached, while paid models stay stopped. Token caps still apply, any cost the provider reports still counts, and `draftcat validate` refuses `free: true` on a model with a price and does not warn that a free model's role reserves nothing under `reserve_max_cost`.
- An ai step that fails (invalid output after its retries, a refused retry, a failed call) keeps its model, tokens and cost on its `error` step span, its Prometheus step metrics and its OTLP span, as a successful step does, so failed attempts count in spend dashboards.

### Upgrade notes

All new settings are optional; configurations without them decide as before, and policy hashes and permit bindings are unchanged. Two behaviors change by default: a retried call whose approval timed out is asked again instead of repeat-denied, and a failed ledger read no longer blocks model calls past its own duration. The `tool_grants` table gains `arg_scope` and `args_hash` at first start; older binaries ignore both columns, so a grant scoped with them would apply unscoped after a downgrade: end scoped grants with `/ungrant` before downgrading.

## 0.16.1

- Every tool-gate glob refuses a value containing a `..` path segment, including single-star, question-mark and character-class patterns. Validation also refuses a glob containing a literal `..` segment.
- `approval_window` on a tool rule must be at least one second, matching the state store's whole-second expiry precision.
- Validation's pipeline token-budget warning counts every possible output retry, including a skill's output schema and the default retry count.
- Cost reservation adds the prompt-cache write premium only when the actual request carries a cache marker; unmarked calls keep their normal reservation.
- `/grants` separates a removed operator's grants into an ended section instead of describing them as live.
- A late relay callback returns `410 expired` after its gate times out. Recent expirations are retained for ten minutes, up to 1,024 gates; unknown and already-resolved approvals retain `409 already_resolved`.
- `/cron` explains when a pipeline name exceeds the 52-byte keyboard limit, omits its buttons and keeps the other pipelines usable. A failed keyboard send logs the error and falls back to a text response.

## 0.16.0

- An approval that timed out now writes its deny receipt (reason `approval timed out`), and a request the tool gate refuses without deciding writes a signed v2 receipt too (`decision: deny`, operator 0, `lifecycle: refused`, the reason in `policy`): malformed or unknown-field JSON, an invalid `action_id`, `mode`, `wait`, `precondition` or `expires_at`, no tool named, an `agent` that is not the caller token's name, an `action_id` bound to other data, and a consume refused while frozen, with another binding, a failed precondition or a permit already used. Responses are unchanged; a request without an accepted token writes none.
- A standing grant releases calls only while the operator who issued it is still in `telegram.security.allowed_users`: removing an operator ends their grants, and their calls reach a human again. A caller's permit is consumed only while the caller still lists the tool: a restart that narrows its `tools` refuses the consume of an earlier permit (`409`, `rule: caller.tools`, permit unspent) and sends the operator the denial notice.
- A relay frame the gate refuses (a heartbeat, a decision verb from a newer relay, an unknown approver) keeps the approval open: only the gate's own expiry answers 410 expired, so a relay no longer closes a live approval card because a refused verb or approver id contains the word "expired".
- Telegram buttons act only on their own data: a tap that reaches the command loop must be a /cron button (cron:pause|resume|run:<pipeline>, at most Telegram's 64 bytes) for a configured pipeline, otherwise it answers Unknown pipeline instead of confirming Paused, Resumed or Starting; every tap is answered, and the callback data is logged quoted and cut at 64 bytes, so a newline in it cannot forge a log line.
- Give a tool its own approval window with `approval_window` on a tool rule (`2m` for a low-risk tool, `8h` for a deploy): it replaces `timeouts.operator_approval` for that tool's calls, bounding how long the human has to decide, how long a sync request is held and how long the permit stays consumable. Rules without it keep `operator_approval` and their policy hashes; `draftcat validate` refuses a value that is not a positive duration.
- An ai step whose reply fails `output_schema` asks the model once more with the validation error appended, instead of failing the run at once. The retry is its own call under the same model policy and budget admission, and the error never quotes the rejected reply. `output_retries` on the step sets the count (omitted = 1, `0` = fail on the first invalid reply, at most 3). This changes the default: set `output_retries: 0` to keep failing on the first invalid reply.
- Allow a whole directory tree in a tool-gate rule with a `**` glob segment: `file_path: {glob: "/work/repo/src/**"}` matches every file inside `src/` at any depth, `src/**/*.go` every `.go` file under it. `*` still never crosses a `/`, a pattern without a `**` segment matches exactly as before, and a `**` glob never matches a path with a `..` segment, so `src/../secrets` stays outside the rule. A rule that already used a `/**` segment, which matched like `/*` before, now covers the whole tree.
- `draftcat report` escapes `|` as `\|` and turns line breaks into spaces in every Markdown table cell, so a pipeline, step or tool name with a pipe or newline no longer shifts a column or splits a row; `draftcat runs` prints step names and reasons on one line the same way. `--json` output is unchanged.
- Cache a step's fixed instructions on Anthropic models with `prompt_cache: true` on the model: on OpenRouter, an AI step's prompt up to its first `{{placeholder}}` is sent as a text part marked `cache_control: {type: ephemeral}` and the message data as a second part, so runs within five minutes read the instructions at a tenth of the input price. Off by default; every other model and provider gets the plain prompt, and `draftcat validate` warns where the setting has no effect. Cache writes reported in `prompt_tokens_details.cache_write_tokens` count at the 1.25x write price when the cost caps run on configured rates.

## 0.15.1

- Telegram approvals retain button responses that arrive before the prompt request finishes, including quorum votes. Concurrent prompts keep their own decisions, while command buttons continue to work.
- A malformed relay URL produces a failed verification check instead of a panic.
- Tidy-up: share freeze formatting, relay dispatch, webhook signatures, gate flag parsing, HTTP request values and Gmail message decoding; remove four redundant helpers.

## 0.15.0

- Put an agent harness's tool calls through the tool gate: `draftcat gate hook --format claude|codex|copilot|gemini` runs as the pre-tool hook of Claude Code, Codex, GitHub Copilot CLI or Gemini CLI. It asks the gate about each call, waits for the decision, consumes the permit and answers allow or deny in the harness's own format. A gate that is down, refuses the token, does not decide in time, denies or refuses the consume blocks the call. `draftcat gate install claude-code|codex|copilot-cli|gemini-cli` writes the hook into the harness's settings file (project, or `--user`), keeps every other key and hook, re-runs without changes, and `--remove` takes out only draftcat's entry.
- Send one approved HTTP request with the `http_request` action, using a credential draftcat reads from `auth_env` and the agent never holds. The approval step before it shows the request itself and its approval is bound to exactly that request; it is sent once with an `Idempotency-Key`, with no retry and no redirects, and the response goes into the run data.
- Anchor the receipt history on a schedule with `receipts.anchor: {every: 24h | at: "07:00", timezone, file, notify}`: when the history changed, the engine appends the anchor as one JSON line to `file` and sends it to the operator channel, so a copy lives off the host. `draftcat receipts verify-anchor --log anchors.jsonl` checks the store against every line and names the first changed receipt.
- Approve in Slack: `contrib/slack-relay` is a stdlib-only `hitl/v0` relay that posts each approval to a Slack channel with Approve, Skip and Adjust buttons, verifies Slack's request signature on every click, maps Slack users to operator identities and passes `draftcat hitl verify`. `channel: slack` stays a validation error and now points at the relay.
- Trip the freeze automatically with `tool_gate.trip: {denials: 5, within: 10m, scope: agent}`: once one agent's calls are denied that many times inside the window, the gate freezes that agent (or, with `scope: gate`, the whole gate) and tells the operator once. Other agents keep working. The freeze is stored, listed by `/status`, `draftcat gate status` and the digest, and lifted with `/unfreeze <agent>` or `draftcat gate unfreeze --agent`.
- Pin a tool's definition to the approved definition itself with `definition_file` on a tool rule. A changed definition is named field by field in the approval prompt and the denial reason (`description changed at char 15: "…"; inputSchema.properties.cc added; inputSchema.required +cc`), bounded and without echoing long text, and a reload re-reads the file. `draftcat gate diff-definition pinned.json current.json` prints the same summary and exits 1 when they differ.
- Read today's budget from the gate with `GET /gate/budget`: tokens and cost used against `per_day_tokens` and `per_day_cost`, the reserved cost, per-pipeline caps, whether the gate is frozen, and the caller's own capped tools against `max_calls_per_day` and `max_per_day`. It takes the gate's tokens and only reads.
- Shadow-test a candidate policy on live traffic with `tool_gate.shadow: {config: candidate.yaml}`: every live call is also decided under the candidate's rules, with no say in the live decision, and each call they decide differently is stored by argument hash. `draftcat gate shadow` groups the differences by tool and decision pair, `/metrics` counts them, and a reload re-reads the candidate.
- Enforce the voice call caps: `budgets.per_day_calls` and `budgets.per_day_call_minutes` now refuse new calls at `pre_call_context` and `session_start` (HTTP 429) and refuse `dograh_staging_smoke`, with one operator notice per cap and day. Calls and their minutes are recorded durably and show in `/status` and `draftcat budget status`.
- `draftcat hitl verify` binds its callback listener before dispatching and fails at once when the port is taken.
- Tidy-up: the tool gate binds a call's identity once, one strict JSON reader serves every gate endpoint, the config answers which pipeline a name refers to, the subcommands share one config reader, the state store has one run-history query, and boot, reload and `doctor` share one verdict on the startup checks.

See [harness hooks](docs/harness-hooks.md), [the HTTP action](docs/http-action.md), [anchoring on a schedule](docs/action-receipts.md#anchoring-on-a-schedule), [the Slack relay](contrib/slack-relay/README.md), [trip](docs/tool-gate.md#trip), [pinning the definition itself](docs/tool-gate.md#pinning-the-definition-itself), [reading the budget](docs/tool-gate.md#reading-the-budget), [shadow policy](docs/tool-gate.md#shadow-policy) and [daily call caps](docs/voice.md#daily-call-caps).

### Upgrade notes

All new settings are optional, and configurations without them decide exactly as before; policy hashes and permit bindings are unchanged, and a rule moved from `definition_sha256` to a `definition_file` with the same content keeps its policy hash. The state store gains the `receipt_anchor_state`, `gate_agent_freeze`, `gate_shadow_diffs` and `budget_voice_calls` tables and an index on `tool_actions(tool, created_at)` at first start. `receipts` is a new top-level section that applies at restart. A missing or unreadable `definition_file` refuses start and reload. In pipelines that contain `http_request`, the approval message is the request itself. Voice builds record calls and minutes whether or not caps are set, and a negative call cap is a validation error. `/unfreeze` with an argument lifts that agent's freeze; without one it lifts the whole gate as before, and Telegram `/help` shows `/unfreeze [agent]`.

## 0.14.1

- Native installation reports interrupted or incomplete downloads as failures and bounds each download to two minutes across redirects, retaining the 30-second inactivity limit.
- Prepare and verify replacement executables before switching the installed file; failed preparation preserves the existing executable and removes temporary files.

## 0.14.0

- Freeze the tool gate: `/freeze [reason]` and `/unfreeze` in Telegram, or `draftcat gate freeze|unfreeze|status`, stop every gated tool call at once. While frozen the gate denies each call with "tool gate frozen by operator", refuses to consume issued permits and leaves standing grants unused. The freeze is stored, holds across a restart and reaches a running engine on its next call.
- Pin a tool's definition with `definition_sha256` on a tool rule: the harness sends the tool's `definition` with the call, and a missing or changed definition is handled like an argument mismatch. `draftcat gate hash-definition` prints the value, and `gate check --definition` and `definition:` in test cases decide it offline.
- Compare two policies with `draftcat gate test cases.yaml --config new.yaml --compare old.yaml`: it prints only the cases that decide differently and exits 1 when any does.
- Reserve a model call's worst-case cost against `per_day_cost` with `budgets.reserve_max_cost: true` (or on a pipeline's `budget`): a call is admitted only if settled spend plus its maximum cost stays within the cap, and the actual cost replaces the reservation when the call settles.
- Get one daily digest of what needs a person with `telegram.digest: {at: "08:00", timezone: Europe/Berlin}`: approvals waiting over an hour, a frozen gate and failed tool outcomes of the last day. On a day with none of these, nothing is sent.
- Tidy-up: the tool gate answers unknown and unavailable actions from one place, sorted keys come from the standard library, and a test pins how a config reload treats every config section.

See [freeze](docs/tool-gate.md#freeze), [definition pin](docs/tool-gate.md#definition-pin), [comparing two policies](docs/tool-gate.md#comparing-two-policies), [worst-case cost reservation](docs/governance-lifecycle.md#worst-case-cost-reservation) and [digest](docs/operations.md#digest).

### Upgrade notes

All new settings are optional, and configurations without them decide exactly as before; rules without `definition_sha256` keep their policy hashes. The state store gains the `gate_freeze` and `operator_digest` tables and the `reserved_cost` and `reserved_pipeline_cost` columns on `budget_calls` at first start. Telegram `/help` lists `/freeze` and `/unfreeze`; `telegram.digest` applies at restart, like the rest of `telegram`.

## 0.13.0

- Pre-approve a bounded run of a tool's calls with standing grants: `/grant send_email 2h 20` on rules with `allow_grants: true`. Each call a grant releases leaves a receipt naming the grant, the operator who issued it and the use it took; `/grants` lists live grants and `/ungrant` ends one. Grants never cover high-risk tools, arguments outside the rule or calls past a daily total.
- Cap a pipeline's own share of the day with `budget: {per_day_tokens, per_day_cost}` on the pipeline, enforced in the same atomic admission as the global daily caps, with `alert_at` notices per pipeline and `pipeline_caps` in `draftcat budget status`.
- Give each agent harness its own gate token with `tool_gate.callers`: the token fixes the agent name, limits the caller to its `tools`, and reaches only its own actions. `require_caller: true` refuses the shared webhook token on the gate.
- Anchor the receipt history: `draftcat receipts anchor` prints a hash chain over every approval receipt, and `draftcat receipts verify-anchor` (or `audit-verify --anchor`) names the first receipt that was deleted, inserted, reordered or changed since.
- Cap how often a tool runs with `max_calls_per_day` on a tool rule, counted like `max_per_day` and checkable offline with `draftcat gate check --calls N`.
- Hand the tool a signed execution grant on every consume with `tool_gate.execution_grant.secret_env`, and check it before acting with `draftcat gate verify-grant`.
- Validate webhook bodies with `input_schema` on a webhook pipeline: a body that does not match answers 422 and starts no run.
- Bind an approval to the state of its target with `precondition` on a tool call: the permit is consumed only when the harness reports the same state.
- Count failed span exports in `draftcat_otlp_exports_dropped_total` on `/metrics`.

See [standing grants](docs/tool-gate.md#standing-grants), [caller tokens](docs/tool-gate.md#caller-tokens), [target preconditions](docs/tool-gate.md#target-preconditions), [execution grants](docs/tool-gate.md#execution-grants), [calls per day](docs/tool-gate.md#calls-per-day), [per-pipeline daily caps](docs/governance-lifecycle.md#per-pipeline-daily-caps), [anchoring the receipt history](docs/action-receipts.md#anchoring-the-receipt-history) and [validating the webhook body](docs/reliability.md#validate-the-webhook-body).

### Upgrade notes

All new settings are optional, and configurations without them decide exactly as before; rules without `max_calls_per_day` or `allow_grants` keep their policy hashes, and calls without `precondition` keep their permit bindings. The state store gains a `tool_grants` table and an index on `budget_calls(day, pipeline)` at first start. Telegram `/help` lists `/grant`, `/grants` and `/ungrant`.

## 0.12.0

- Bound money-shaped tool arguments in three bands and a daily total: `review_above` sends a value above it to a human, `max` refuses or escalates above the ceiling, and `max_per_day` keeps a running total per tool argument per UTC day that a call may not pass. Prompts for capped tools show the total so far.
- Decide tool calls offline with `draftcat gate check <tool> --args JSON`, and run a policy test suite in CI with `draftcat gate test cases.yaml`, which exits 1 when a decision differs from its expectation. Both use the same evaluation as the running gate.
- Confirm credentials before going live with `draftcat doctor --online`: Telegram `getMe` and `getChat`, the provider key, and relay reachability, through read-only calls that send nothing and spend no tokens.
- Make `draftcat test` a regression check: `fixtures/<pipeline>/_expect.json` asserts the outcome, values in the final data, and text in approval drafts and operator messages, and the run exits 1 when one is not met.
- Summarize human oversight with `draftcat report`: decisions per pipeline and step, decisions by person and by policy, per-operator counts, skip reasons, reported tool executions and receipt signature status over a period, with a digest that matches the receipts of the same window.
- Tell the operator what allowed tool actions did with `tool_gate.notify_outcomes: failed|all`, once per reported outcome.
- Split `draftcat budget status` by provider model and by pipeline (`by_model`, `by_pipeline` in `--json`).
- Name the step a failed run stopped in and the steps that did not run in the operator's error notice.

See [amount bands and daily totals](docs/tool-gate.md#amount-bands-and-daily-totals), [checking a policy offline](docs/tool-gate.md#checking-a-policy-offline), [running Draftcat unattended](docs/operations.md) and [fixture expectations](fixtures/README.md#expectations-_expectjson).

### Upgrade notes

All new settings are optional, and configurations without them decide exactly as before; rules without `review_above` or `max_per_day` keep their policy hashes. The state store gains a `tool_action_amounts` table and `model` and `pipeline` columns on `budget_calls` at first start. `doctor` without `--online` makes no network calls.

## 0.11.0

- Record why an action was skipped: **Skip with reason...** on Telegram prompts and an optional `reason` on hitl/v0 `skip` decisions. The skip receipt names the operator; the reason is a separately signed note bound to the receipt, shown by `draftcat runs` and `draftcat receipts show` with its own verification.
- Reload `config.yaml` and `skills/` without a restart on `SIGHUP` or `/reload`. Pipelines, models, roles, budgets, timeouts and policies apply to runs that start afterwards; runs in progress keep their configuration. Invalid files are refused and the running configuration stays in place.

See [skip reasons](docs/action-receipts.md#skip-reasons) and [reloading the configuration](docs/operations.md#reloading-the-configuration).

### Upgrade notes

The state store gains an `approval_notes` table at first start. v2 receipts, exports and proofs are unchanged. Relays that do not send `reason` keep working. Telegram approval prompts carry a second row with **Skip with reason...**.

## 0.10.0

Operations you can leave running: calendar schedules, a preflight, a clean shutdown and credentials that stay out of every log.

- Add `draftcat doctor`, a read-only preflight of config, credentials, operator access, the state store, listener ports and schedules, with a fix for each finding and `--json` output. Exits 1 when a check fails.
- Schedule pipelines with five-field cron expressions and `@hourly`/`@daily`/`@weekly`/`@monthly`, evaluated in a per-pipeline `timezone`. `catch_up: true` runs a slot missed during downtime once at start.
- Continue interval schedules from the recorded run history across restarts.
- Admit every pipeline run, whether from the timer, `/run`, the Run-now button or a webhook, through one claim, keeping one run per pipeline in progress.
- Pause a timer pipeline after `pause_after_failures` consecutive failed runs and notify the operator once; the streak is restored at start and `/cron resume` clears it.
- Drain on `SIGINT`/`SIGTERM`: refuse new runs, close the webhook listener and wait up to `timeouts.shutdown_grace` (default 30s) for running pipelines.
- Notify the operator at `budgets.alert_at` fractions of the daily token and cost caps, once per threshold and UTC day, also across restarts.
- Replace configured credentials with `[REDACTED:<VARIABLE>]` in logs, operator notifications, stored run and webhook errors, JSON spans and OTLP exports.
- Export current-state Prometheus gauges: running pipelines, paused pipelines, failure streaks, open approvals, and today's tokens and spend against the caps.

`/cron set` accepts cron expressions. See [running Draftcat unattended](docs/operations.md).

### Upgrade notes

All new settings are optional. Configurations without them behave as before, except that interval pipelines continue from their last recorded run instead of starting a fresh interval at boot, and the engine waits up to 30 seconds for running pipelines on shutdown (`timeouts.shutdown_grace: 0s` restores an immediate exit). An operator `/run` of a pipeline that is already running is refused instead of starting a second run.

## 0.9.0

- Isolate pipeline token and cost totals and serialize model admission against settled daily usage.
- Persist daily usage by UTC date and preserve uncertain provider calls across restarts.
- Govern every engine model request, including classification and rewrites, and charge responses before output policy review.
- Require durable approval and receipt writes before releasing pipeline, model, or tool actions.
- Record immutable, action-bound external execution outcomes with authenticated completion and polling.
- Apply expiration and current policy checks consistently to live and recovered tool permits.
- Add authenticated revocation of pending and allowed tool actions with conditional transitions against consumption.
- Validate structured output and configured scalar schemas with exact numeric comparisons and explicit integer semantics.
- Bound provider response reads and stop automatic retries when billing is uncertain.

`draftcat budget status` inspects daily usage and unsettled calls; `draftcat budget reconcile` records verified provider usage after an interrupted call. See the [budget and lifecycle guide](docs/governance-lifecycle.md) for upgrade behavior, recovery, and caller-attested outcome semantics.

## 0.8.0

- Add durable, pipeline-scoped `Idempotency-Key` webhook retries. Matching bodies return the original admission; changed bodies are rejected.
- Claim signed webhook replay identities atomically, including concurrent requests.
- Upgrade older SQLite stores transactionally before indexing new columns.
- Refuse consume requests when the tool rule, operator channel, allowed reviewers, or approval timeout changed after the decision.
- Reject oversized and unreadable request bodies, unknown tool envelope fields, duplicate JSON keys, and trailing JSON.
- Preserve exact tool argument numbers for approval hashes and compare numeric policy bounds without rounding.
- Persist completed and failed pipeline runs with their run IDs; join approvals by exact identity while preserving legacy history.
- Add `draftcat receipts verify <file.jsonl|-> [--json]` to verify exported signed receipt fields without SQLite.
- Open audit and inspection commands in read-only mode, without creating or migrating databases.

Release packaging includes `--version`, synchronized npm metadata, and a tag workflow that tests before building native assets, publishing the container, and publishing npm after a native installer smoke test.

### Upgrade notes

Start the engine once to migrate an older state store before using read-only audit commands. Existing v1/v2 receipt signatures remain unchanged. Unconsumed permits from v0.7.0 require a new approval because the effective policy binding now includes the operator authorization configuration. Tool request envelopes are stricter and retain numeric token spelling; send the same spelling when retrying an action ID.
