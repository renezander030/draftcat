package state

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/renezander030/draftcat/internal/approval"
	_ "modernc.org/sqlite"
)

// StateStore is a SQLite-backed persistence layer for cross-run pipeline
// state. Two responsibilities:
//   - Dedup: track item IDs (Gmail messages, GHL contacts/conversations) so
//     pipelines don't re-process the same item every scheduled tick.
//   - Audit: append-only log of pipeline runs (start, end, status, error)
//     for forensics.
//
// The store is opened once at startup and shared across all pipelines via the
// package-level `state` var.
type StateStore struct {
	db *sql.DB
}

func OpenStateStore(path string) (*StateStore, error) {
	if path == memoryPath {
		return openMemoryStateStore()
	}
	db, err := openStateDB(path)
	if err != nil {
		return nil, err
	}
	if err := initStateSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &StateStore{db: db}, nil
}

func openStateDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open state store %s: %w", path, err)
	}
	// Keep the connection-level pragmas on every operation in this store.
	// SQLite permits one writer; separate store handles can share the WAL.
	// For :memory: the one connection is the database itself.
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), `PRAGMA journal_mode=WAL; PRAGMA synchronous=`+storeSync+`; PRAGMA busy_timeout=5000;`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("state store pragmas: %w", err)
	}
	return db, nil
}

// storeSync is the PRAGMA synchronous every store opens with. Nothing in
// the engine changes it. The short test runs of this package and of the
// root package turn it OFF from TestMain through SkipFsyncForShortTests:
// on a busy disk the fsyncs at each store's checkpoint were the largest and
// least steady part of the short suite's time. The full suite keeps NORMAL,
// so it still runs the engine's own path.
var storeSync = "NORMAL"

// SkipFsyncForShortTests makes stores opened afterwards skip fsync
// (PRAGMA synchronous=OFF). It exists only for -short test runs: no
// engine code calls it, so the linker drops it from the shipped binary,
// and internal/ keeps it out of reach of other modules.
func SkipFsyncForShortTests() { storeSync = "OFF" }

const memoryPath = ":memory:"

// memoryImage is a fresh in-memory store with the full schema, serialized
// once per process. Creating the schema is most of the cost of opening a
// store; an in-memory store starts empty, so it can start from this copy.
var memoryImage struct {
	once sync.Once
	buf  []byte
	err  error
}

// sqliteImage is the part of the sqlite driver connection that copies a
// database out of and into a connection.
type sqliteImage interface {
	Serialize() ([]byte, error)
	Deserialize([]byte) error
}

func openMemoryStateStore() (*StateStore, error) {
	memoryImage.once.Do(func() {
		db, err := openStateDB(memoryPath)
		if err != nil {
			memoryImage.err = err
			return
		}
		defer func() { _ = db.Close() }()
		if err := initStateSchema(db); err != nil {
			memoryImage.err = err
			return
		}
		memoryImage.err = rawConn(db, func(c sqliteImage) (err error) {
			memoryImage.buf, err = c.Serialize()
			return err
		})
	})
	if memoryImage.err != nil {
		return nil, fmt.Errorf("state store schema image: %w", memoryImage.err)
	}
	db, err := openStateDB(memoryPath)
	if err != nil {
		return nil, err
	}
	if err := rawConn(db, func(c sqliteImage) error { return c.Deserialize(memoryImage.buf) }); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("state store schema image: %w", err)
	}
	return &StateStore{db: db}, nil
}

func rawConn(db *sql.DB, f func(sqliteImage) error) error {
	conn, err := db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	return conn.Raw(func(dc any) error {
		c, ok := dc.(sqliteImage)
		if !ok {
			return fmt.Errorf("sqlite driver connection %T cannot copy a database", dc)
		}
		return f(c)
	})
}

// OpenStateStoreReadOnly inspects an existing store without creating or migrating it.
// Older stores must first be opened by the engine to apply their migrations.
func OpenStateStoreReadOnly(path string) (*StateStore, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	uriPath := filepath.ToSlash(absolute)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	u := url.URL{Scheme: "file", Path: uriPath}
	q := u.Query()
	q.Set("mode", "ro")
	q.Set("_pragma", "busy_timeout(5000)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &StateStore{db: db}, nil
}

func initStateSchema(db *sql.DB) error {
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	const schema = `
CREATE TABLE IF NOT EXISTS seen_items (
    pipeline TEXT NOT NULL,
    scope    TEXT NOT NULL,
    item_id  TEXT NOT NULL,
    seen_at  INTEGER NOT NULL,
    PRIMARY KEY (pipeline, scope, item_id)
);
CREATE TABLE IF NOT EXISTS pipeline_runs (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    pipeline    TEXT NOT NULL,
    started_at  INTEGER NOT NULL,
    ended_at    INTEGER NOT NULL,
    status      TEXT NOT NULL,
    error_text  TEXT,
    run_id      TEXT NOT NULL DEFAULT ''       -- minted at run start; joins to action_approvals
);
CREATE INDEX IF NOT EXISTS idx_runs_pipeline ON pipeline_runs(pipeline, started_at DESC);
CREATE TABLE IF NOT EXISTS action_approvals (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    pipeline     TEXT    NOT NULL,
    step         TEXT    NOT NULL,
    decided_at   INTEGER NOT NULL,           -- unix seconds
    decision     TEXT    NOT NULL,           -- approve|skip|adjust|timeout|quorum_fail
    operator_id  INTEGER NOT NULL,           -- TG user id; 0 for system/timeout
    payload_hash TEXT    NOT NULL,           -- sha256 hex of the exact draft shown
    quorum_n     INTEGER NOT NULL DEFAULT 1, -- approvals required
    quorum_got   INTEGER NOT NULL DEFAULT 1, -- approvals collected
    nonce        TEXT    NOT NULL DEFAULT '', -- per-row random; anti-replay
    signature    TEXT    NOT NULL DEFAULT '', -- HMAC receipt over the row's fields (empty = unsigned)
    run_id       TEXT    NOT NULL DEFAULT '', -- the pipeline run this decision released
    policy       TEXT    NOT NULL DEFAULT '', -- rule that released it when decision='policy_approve'
    receipt_version INTEGER NOT NULL DEFAULT 1,
    receipt_id   TEXT    NOT NULL DEFAULT '',
    action_id    TEXT    NOT NULL DEFAULT '',
    policy_hash  TEXT    NOT NULL DEFAULT '',
    binding_hash TEXT    NOT NULL DEFAULT '',
    expires_at   INTEGER NOT NULL DEFAULT 0,
    lifecycle    TEXT    NOT NULL DEFAULT 'decided'
);
CREATE INDEX IF NOT EXISTS idx_approvals_pipeline ON action_approvals(pipeline, decided_at DESC);
CREATE TABLE IF NOT EXISTS approval_notes (
    receipt_id  TEXT    NOT NULL PRIMARY KEY, -- the decision receipt this note explains
    operator_id INTEGER NOT NULL,
    reason      TEXT    NOT NULL,
    noted_at    INTEGER NOT NULL,
    nonce       TEXT    NOT NULL DEFAULT '',
    signature   TEXT    NOT NULL DEFAULT ''   -- HMAC over the note (empty = unsigned)
);
CREATE TABLE IF NOT EXISTS pending_approvals (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    pipeline     TEXT    NOT NULL,
    step         TEXT    NOT NULL,
    payload_hash TEXT    NOT NULL,           -- sha256 hex of the draft shown (never the draft)
    quorum_n     INTEGER NOT NULL DEFAULT 1, -- approvals required
    opened_at    INTEGER NOT NULL,           -- unix seconds the gate was opened
    expires_at   INTEGER NOT NULL,           -- unix seconds the gate would time out
    status       TEXT    NOT NULL            -- pending|resolved|interrupted
);
CREATE INDEX IF NOT EXISTS idx_pending_status ON pending_approvals(status, opened_at);
CREATE TABLE IF NOT EXISTS tool_actions (
    action_id    TEXT PRIMARY KEY,
    tool         TEXT NOT NULL,
    agent        TEXT NOT NULL DEFAULT '',
    run_id       TEXT NOT NULL DEFAULT '',
    args_hash    TEXT NOT NULL,
    policy_hash  TEXT NOT NULL,
    binding_hash TEXT NOT NULL,
    status       TEXT NOT NULL,
    decision     TEXT NOT NULL DEFAULT '',
    reason       TEXT NOT NULL DEFAULT '',
    decided_by   TEXT NOT NULL DEFAULT '',
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,
    consumed_at  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_tool_actions_status ON tool_actions(status, updated_at);
CREATE TABLE IF NOT EXISTS tool_execution_outcomes (
    action_id    TEXT PRIMARY KEY REFERENCES tool_actions(action_id),
    binding_hash TEXT NOT NULL,
    status       TEXT NOT NULL CHECK(status IN ('succeeded','failed')),
    result_hash  TEXT NOT NULL DEFAULT '',
    completed_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS tool_action_amounts (
    action_id    TEXT NOT NULL REFERENCES tool_actions(action_id),
    arg          TEXT NOT NULL,              -- argument carrying max_per_day
    amount       TEXT NOT NULL,              -- exact decimal as the call sent it
    day          TEXT NOT NULL,              -- UTC date the call was made
    PRIMARY KEY (action_id, arg)
);
CREATE INDEX IF NOT EXISTS idx_tool_amounts_day ON tool_action_amounts(day, arg);
CREATE TABLE IF NOT EXISTS tool_grants (
    grant_id     TEXT PRIMARY KEY,
    tool         TEXT NOT NULL,
    agent        TEXT NOT NULL DEFAULT '',   -- '' = any agent
    granted_by   INTEGER NOT NULL,           -- operator who issued it
    granted_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,
    max_uses     INTEGER NOT NULL,
    uses         INTEGER NOT NULL DEFAULT 0,
    revoked_at   INTEGER NOT NULL DEFAULT 0,
    revoked_by   INTEGER NOT NULL DEFAULT 0,
    arg_scope    TEXT NOT NULL DEFAULT '',   -- JSON {arg: glob}; '' = any arguments
    args_hash    TEXT NOT NULL DEFAULT ''    -- only calls with exactly these arguments; '' = any
);
CREATE INDEX IF NOT EXISTS idx_tool_grants_tool ON tool_grants(tool, expires_at);
CREATE TABLE IF NOT EXISTS budget_days (
    day          TEXT PRIMARY KEY,
    tokens       INTEGER NOT NULL DEFAULT 0,
    cost         REAL NOT NULL DEFAULT 0,
    calls        INTEGER NOT NULL DEFAULT 0,
    call_minutes INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS budget_calls (
    call_id      TEXT PRIMARY KEY,
    day          TEXT NOT NULL,
    status       TEXT NOT NULL,
    tokens       INTEGER NOT NULL DEFAULT 0,
    cost         REAL NOT NULL DEFAULT 0,
    created_at   INTEGER NOT NULL,
    settled_at   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_budget_calls_status ON budget_calls(status);
CREATE TABLE IF NOT EXISTS budget_voice_calls (
    call_id      TEXT PRIMARY KEY,           -- the voice session id
    day          TEXT NOT NULL,              -- UTC date the call is counted on
    status       TEXT NOT NULL,              -- open|ended|refused
    admitted_at  INTEGER NOT NULL,
    ended_at     INTEGER NOT NULL DEFAULT 0,
    minutes      INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS webhook_admissions (
    id          TEXT PRIMARY KEY,
    pipeline    TEXT NOT NULL,
    body_hash   TEXT NOT NULL,
    idempotency_key TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL,
    error_text  TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_webhook_admissions_status ON webhook_admissions(status, created_at);
CREATE TABLE IF NOT EXISTS gate_freeze (
    id           INTEGER PRIMARY KEY CHECK (id = 1),
    frozen       INTEGER NOT NULL DEFAULT 0,
    reason       TEXT NOT NULL DEFAULT '',
    by           TEXT NOT NULL DEFAULT '',
    at           INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS gate_agent_freeze (
    agent        TEXT PRIMARY KEY,
    frozen       INTEGER NOT NULL DEFAULT 0,
    reason       TEXT NOT NULL DEFAULT '',
    by           TEXT NOT NULL DEFAULT '',   -- who set the current state: trip, cli, telegram:<id>
    at           INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS gate_shadow_diffs (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    at              INTEGER NOT NULL,
    agent           TEXT NOT NULL DEFAULT '',
    tool            TEXT NOT NULL,
    args_hash       TEXT NOT NULL,             -- the arguments themselves are never stored
    live_decision   TEXT NOT NULL,
    live_rule       TEXT NOT NULL DEFAULT '',
    live_reason     TEXT NOT NULL DEFAULT '',
    shadow_decision TEXT NOT NULL,
    shadow_rule     TEXT NOT NULL DEFAULT '',
    shadow_reason   TEXT NOT NULL DEFAULT '',
    candidate_hash  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_gate_shadow_at ON gate_shadow_diffs(at);
CREATE TABLE IF NOT EXISTS operator_digest (
    id           INTEGER PRIMARY KEY CHECK (id = 1),
    last_day     TEXT NOT NULL DEFAULT ''     -- local date the digest was last evaluated for
);
CREATE TABLE IF NOT EXISTS receipt_anchor_state (
    id           INTEGER PRIMARY KEY CHECK (id = 1),
    slot_at      INTEGER NOT NULL DEFAULT 0,  -- when the last scheduled anchor was handled
    link         TEXT NOT NULL DEFAULT '',    -- the anchor taken then
    file         TEXT NOT NULL DEFAULT '',    -- the file the last anchor line went to
    file_link    TEXT NOT NULL DEFAULT '',    -- the anchor in that line
    notify_link  TEXT NOT NULL DEFAULT ''     -- the anchor last sent to the operator
);
`
	if _, err := tx.ExecContext(context.Background(), schema); err != nil {
		return err
	}
	// Migrate stores created before signed receipts existed: add the columns if
	// missing. SQLite has no "ADD COLUMN IF NOT EXISTS", so run the ALTER and
	// tolerate the duplicate-column error on stores that already have them.
	columns, err := tableColumns(tx)
	if err != nil {
		return err
	}
	for _, alter := range []string{
		`ALTER TABLE action_approvals ADD COLUMN nonce TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE action_approvals ADD COLUMN signature TEXT NOT NULL DEFAULT ''`,
		// run_id is a correlation column, deliberately outside the receipt
		// signature: adding a field to internal/approval.Fields would
		// invalidate the HMAC on every row signed before this release, so an
		// existing store would fail audit-verify after an upgrade. Rows written
		// from here on carry both a run_id and a receipt that still verifies.
		`ALTER TABLE action_approvals ADD COLUMN run_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE pipeline_runs ADD COLUMN run_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE action_approvals ADD COLUMN policy TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE action_approvals ADD COLUMN receipt_version INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE action_approvals ADD COLUMN receipt_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE action_approvals ADD COLUMN action_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE action_approvals ADD COLUMN policy_hash TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE action_approvals ADD COLUMN binding_hash TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE action_approvals ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE action_approvals ADD COLUMN lifecycle TEXT NOT NULL DEFAULT 'decided'`,
		`ALTER TABLE webhook_admissions ADD COLUMN idempotency_key TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE budget_calls ADD COLUMN model TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE budget_calls ADD COLUMN pipeline TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE budget_calls ADD COLUMN reserved_cost REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE budget_calls ADD COLUMN reserved_pipeline_cost REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE tool_grants ADD COLUMN arg_scope TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE tool_grants ADD COLUMN args_hash TEXT NOT NULL DEFAULT ''`,
	} {
		// Skip a column the store already has: a failed ALTER makes SQLite
		// reread and reparse the whole schema: skipping them cut opening
		// a file store from ~76ms to ~30ms.
		f := strings.Fields(alter) // ALTER TABLE <table> ADD COLUMN <column> ...
		if columns[f[2]+"."+f[5]] {
			continue
		}
		if _, err := tx.ExecContext(context.Background(), alter); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			return err
		}
	}
	if _, err := tx.ExecContext(context.Background(), `
 CREATE INDEX IF NOT EXISTS idx_runs_runid ON pipeline_runs(run_id);
 CREATE INDEX IF NOT EXISTS idx_approvals_runid ON action_approvals(run_id);
 CREATE UNIQUE INDEX IF NOT EXISTS idx_webhook_idempotency ON webhook_admissions(pipeline, idempotency_key) WHERE idempotency_key <> '';
 CREATE INDEX IF NOT EXISTS idx_budget_calls_day_pipeline ON budget_calls(day, pipeline);
 CREATE INDEX IF NOT EXISTS idx_tool_actions_tool_created ON tool_actions(tool, created_at);
 `); err != nil {
		return err
	}
	return tx.Commit()
}

// tableColumns lists every column of every table as "table.column".
func tableColumns(tx *sql.Tx) (map[string]bool, error) {
	rows, err := tx.QueryContext(context.Background(), `SELECT m.name || '.' || p.name FROM sqlite_master m, pragma_table_info(m.name) p WHERE m.type = 'table'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	columns := map[string]bool{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		columns[c] = true
	}
	return columns, rows.Err()
}

// TryMarkSeen atomically claims one item. Exactly one concurrent caller wins.
func (s *StateStore) TryMarkSeen(pipeline, scope, id string, at time.Time) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("state store unavailable")
	}
	res, err := s.db.ExecContext(context.Background(), `INSERT OR IGNORE INTO seen_items (pipeline, scope, item_id, seen_at) VALUES (?, ?, ?, ?)`, pipeline, scope, id, at.Unix())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// FilterUnseen returns the subset of ids not previously marked as seen for
// (pipeline, scope). Order is preserved.
func (s *StateStore) FilterUnseen(pipeline, scope string, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(ids)), ",")
	q := fmt.Sprintf(`SELECT item_id FROM seen_items WHERE pipeline=? AND scope=? AND item_id IN (%s)`, placeholders)
	args := make([]interface{}, 0, len(ids)+2)
	args = append(args, pipeline, scope)
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]struct{}, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		seen[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; !ok {
			out = append(out, id)
		}
	}
	return out, nil
}

// MarkSeen records ids as seen for (pipeline, scope). Duplicate inserts are
// silently ignored.
func (s *StateStore) MarkSeen(pipeline, scope string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO seen_items (pipeline, scope, item_id, seen_at) VALUES (?, ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer stmt.Close()
	now := time.Now().Unix()
	for _, id := range ids {
		if _, err := stmt.Exec(pipeline, scope, id, now); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// RecordRun appends a pipeline run record. Failures here are surfaced but
// must not halt the engine — observability is best-effort.
func (s *StateStore) RecordRun(pipeline string, started, ended time.Time, runErr error) error {
	return s.RecordRunForID("", pipeline, started, ended, runErr)
}

// RecordRunForID records the exact identity carried by this run's approvals.
func (s *StateStore) RecordRunForID(runID, pipeline string, started, ended time.Time, runErr error) error {
	status := "ok"
	var errText string
	if runErr != nil {
		status = "error"
		errText = runErr.Error()
	}
	_, err := s.db.Exec(
		`INSERT INTO pipeline_runs (run_id, pipeline, started_at, ended_at, status, error_text) VALUES (?, ?, ?, ?, ?, ?)`,
		runID, pipeline, started.Unix(), ended.Unix(), status, errText,
	)
	return err
}

// RunRecord is one row of pipeline_runs.
type RunRecord struct {
	RunID     string
	Pipeline  string
	StartedAt time.Time
	EndedAt   time.Time
	Status    string
	Error     string
}

// RecentRuns returns the last n runs for a pipeline, newest first. Used by
// the /status operator command.
func (s *StateStore) RecentRuns(pipeline string, n int) ([]RunRecord, error) {
	return s.queryRuns(`WHERE pipeline=? ORDER BY started_at DESC LIMIT ?`, pipeline, n)
}

// AllRecentRuns is RecentRuns across every pipeline, newest first. Used by
// `draftcat runs` when no pipeline is named.
func (s *StateStore) AllRecentRuns(n int) ([]RunRecord, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	return s.queryRuns(`ORDER BY started_at DESC LIMIT ?`, n)
}

func (s *StateStore) queryRuns(tail string, args ...interface{}) ([]RunRecord, error) {
	// #nosec G202 -- tail is a constant clause at every call site; values are bound parameters.
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT run_id, pipeline, started_at, ended_at, status, COALESCE(error_text,'') FROM pipeline_runs `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []RunRecord
	for rows.Next() {
		var r RunRecord
		var st, en int64
		if err := rows.Scan(&r.RunID, &r.Pipeline, &st, &en, &r.Status, &r.Error); err != nil {
			return nil, err
		}
		r.StartedAt = time.Unix(st, 0)
		r.EndedAt = time.Unix(en, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- Action approval audit (append-only) ---
//
// action_approvals is the durable "who approved which payload, when" log that
// records action approval evidence. It is append-only BY CONVENTION:
// only RecordApproval writes to it; no code path issues UPDATE or DELETE. It
// stores the sha256 of the draft (payload_hash), NEVER the draft itself — the
// audit log must not become a second copy of customer PII.

// ApprovalRecord is one row of the action_approvals audit table. Nonce and
// Signature are the tamper-evidence receipt: empty on rows written before signing
// was configured (or when no secret is set), otherwise an HMAC over the other
// fields under the operator's approval-signing secret.
type ApprovalRecord struct {
	ID          int64
	Version     int
	ReceiptID   string
	RunID       string
	ActionID    string
	Pipeline    string
	Step        string
	DecidedAt   time.Time
	Decision    string
	OperatorID  int64
	PayloadHash string
	QuorumN     int
	QuorumGot   int
	Nonce       string
	Signature   string
	Policy      string
	PolicyHash  string
	BindingHash string
	ExpiresAt   time.Time
	Lifecycle   string
}

// ApprovalEnvelope contains every immutable field written into a v2 receipt.
// Payloads remain represented only by hashes.
type ApprovalEnvelope struct {
	ReceiptID   string
	RunID       string
	ActionID    string
	Pipeline    string
	Step        string
	DecidedAt   time.Time
	Decision    string
	OperatorID  int64
	PayloadHash string
	QuorumN     int
	QuorumGot   int
	Nonce       string
	Signature   string
	Policy      string
	PolicyHash  string
	BindingHash string
	ExpiresAt   time.Time
	Lifecycle   string
}

// FieldsV2 is the exact field set a v2 receipt signature covers. Times are
// signed as Unix seconds as they stand; a zero ExpiresAt is not mapped to 0
// here (VerifyApprovalRecord does that for rows read back from the store).
func (e ApprovalEnvelope) FieldsV2() approval.FieldsV2 {
	return approval.FieldsV2{
		ReceiptID: e.ReceiptID, RunID: e.RunID, ActionID: e.ActionID,
		Pipeline: e.Pipeline, Step: e.Step, DecidedAt: e.DecidedAt.Unix(),
		Decision: e.Decision, OperatorID: e.OperatorID, PayloadHash: e.PayloadHash,
		Policy: e.Policy, PolicyHash: e.PolicyHash, BindingHash: e.BindingHash,
		ExpiresAt: e.ExpiresAt.Unix(), QuorumN: e.QuorumN, QuorumGot: e.QuorumGot,
	}
}

// RecordApproval appends one approval-decision row. Called on every terminal
// decision (approve/skip/adjust/timeout/quorum_fail). A failure is
// surfaced to the caller; required authorization persistence must block release. nonce and signature carry
// the receipt; pass "" for both to record an unsigned row (no secret configured).
func (s *StateStore) RecordApproval(pipeline, step string, decidedAt time.Time,
	decision string, operatorID int64, payloadHash string, quorumN, quorumGot int,
	nonce, signature string) error {
	return s.RecordApprovalForRun("", pipeline, step, decidedAt, decision, operatorID, payloadHash, quorumN, quorumGot, nonce, signature)
}

// RecordApprovalForRun is RecordApproval with the run identity attached, so the
// audit trail can answer which run a decision released rather than only which
// pipeline. runID may be "" for callers with no run context (the standalone
// approval path), which reproduces the previous behavior exactly. These legacy
// v1 rows never carry a policy: a policy release is written by RecordApprovalV2.
func (s *StateStore) RecordApprovalForRun(runID, pipeline, step string, decidedAt time.Time,
	decision string, operatorID int64, payloadHash string, quorumN, quorumGot int,
	nonce, signature string) error {
	_, err := s.db.ExecContext(context.Background(),
		`INSERT INTO action_approvals (pipeline, step, decided_at, decision, operator_id, payload_hash, quorum_n, quorum_got, nonce, signature, run_id, policy)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		pipeline, step, decidedAt.Unix(), decision, operatorID, payloadHash, quorumN, quorumGot, nonce, signature, runID, "",
	)
	return err
}

// RecordApprovalV2 appends a versioned, action-bound receipt. Legacy writers
// continue through RecordApprovalForRun and retain v1 verification semantics.
func (s *StateStore) RecordApprovalV2(e ApprovalEnvelope) error {
	lifecycle := e.Lifecycle
	if lifecycle == "" {
		lifecycle = "decided"
	}
	_, err := s.db.ExecContext(context.Background(),
		`INSERT INTO action_approvals
		 (pipeline, step, decided_at, decision, operator_id, payload_hash, quorum_n, quorum_got,
		  nonce, signature, run_id, policy, receipt_version, receipt_id, action_id, policy_hash,
		  binding_hash, expires_at, lifecycle)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 2, ?, ?, ?, ?, ?, ?)`,
		e.Pipeline, e.Step, e.DecidedAt.Unix(), e.Decision, e.OperatorID, e.PayloadHash,
		e.QuorumN, e.QuorumGot, e.Nonce, e.Signature, e.RunID, e.Policy, e.ReceiptID,
		e.ActionID, e.PolicyHash, e.BindingHash, e.ExpiresAt.Unix(), lifecycle,
	)
	return err
}

const approvalColumns = `id, receipt_version, receipt_id, run_id, action_id,
	 pipeline, step, decided_at, decision, operator_id, payload_hash, quorum_n, quorum_got,
	 nonce, signature, policy, policy_hash, binding_hash, expires_at, lifecycle`

func scanApproval(scan func(...interface{}) error) (ApprovalRecord, error) {
	var r ApprovalRecord
	var decided, expires int64
	err := scan(&r.ID, &r.Version, &r.ReceiptID, &r.RunID, &r.ActionID,
		&r.Pipeline, &r.Step, &decided, &r.Decision, &r.OperatorID, &r.PayloadHash,
		&r.QuorumN, &r.QuorumGot, &r.Nonce, &r.Signature, &r.Policy, &r.PolicyHash,
		&r.BindingHash, &expires, &r.Lifecycle)
	if err != nil {
		return r, err
	}
	r.DecidedAt = time.Unix(decided, 0)
	if expires > 0 {
		r.ExpiresAt = time.Unix(expires, 0)
	}
	return r, nil
}

// ApprovalsForRun returns every approval decision recorded against one run, in
// decision order. This is the join the audit trail previously could not make.
func (s *StateStore) ApprovalsForRun(runID string) ([]ApprovalRecord, error) {
	return s.queryApprovals(`WHERE run_id=? ORDER BY decided_at ASC, id ASC`, runID)
}

// ApprovalsForPipeline returns the last n approval rows for a pipeline,
// newest-first.
func (s *StateStore) ApprovalsForPipeline(pipeline string, n int) ([]ApprovalRecord, error) {
	return s.queryApprovals(`WHERE pipeline=? ORDER BY decided_at DESC, id DESC LIMIT ?`, pipeline, n)
}

// AllApprovals returns the newest receipt rows across every pipeline.
func (s *StateStore) AllApprovals(n int) ([]ApprovalRecord, error) {
	return s.queryApprovals(`ORDER BY decided_at DESC, id DESC LIMIT ?`, n)
}

// queryApprovals reads receipt rows; tail is the WHERE/ORDER/LIMIT clause.
func (s *StateStore) queryApprovals(tail string, args ...interface{}) ([]ApprovalRecord, error) {
	// #nosec G202 -- tail is a constant clause at every call site; values are bound parameters.
	rows, err := s.db.QueryContext(context.Background(), `SELECT `+approvalColumns+` FROM action_approvals `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ApprovalRecord
	for rows.Next() {
		r, err := scanApproval(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ApprovalByReceiptID looks up one receipt by its stable public id.
func (s *StateStore) ApprovalByReceiptID(id string) (ApprovalRecord, error) {
	row := s.db.QueryRowContext(context.Background(),
		`SELECT `+approvalColumns+` FROM action_approvals WHERE receipt_id=? OR (receipt_id='' AND CAST(id AS TEXT)=?) ORDER BY id DESC LIMIT 1`, id, id)
	return scanApproval(row.Scan)
}

// ApprovalVerification pairs an audit row with the result of checking its receipt.
type ApprovalVerification struct {
	Record ApprovalRecord
	Status string // "ok" | "tampered" | "unsigned"
}

// VerifyApprovalRecord checks one receipt and preserves the explicit unsigned
// state for rows written without a signing secret.
func VerifyApprovalRecord(secret []byte, r ApprovalRecord) string {
	if r.Signature == "" {
		return "unsigned"
	}
	ok := false
	if r.Version >= 2 {
		expires := int64(0)
		if !r.ExpiresAt.IsZero() {
			expires = r.ExpiresAt.Unix()
		}
		ok = approval.VerifyV2(secret, approval.FieldsV2{
			ReceiptID: r.ReceiptID, RunID: r.RunID, ActionID: r.ActionID,
			Pipeline: r.Pipeline, Step: r.Step, DecidedAt: r.DecidedAt.Unix(),
			Decision: r.Decision, OperatorID: r.OperatorID, PayloadHash: r.PayloadHash,
			Policy: r.Policy, PolicyHash: r.PolicyHash, BindingHash: r.BindingHash,
			ExpiresAt: expires, QuorumN: r.QuorumN, QuorumGot: r.QuorumGot,
		}, r.Nonce, r.Signature)
	} else {
		ok = approval.Verify(secret, approval.Fields{
			Pipeline: r.Pipeline, Step: r.Step, DecidedAt: r.DecidedAt.Unix(),
			Decision: r.Decision, OperatorID: r.OperatorID, PayloadHash: r.PayloadHash,
			QuorumN: r.QuorumN, QuorumGot: r.QuorumGot,
		}, r.Nonce, r.Signature)
	}
	if ok {
		return "ok"
	}
	return "tampered"
}

// VerifyApprovals re-checks the receipts on the last n approval rows for a
// pipeline under secret. "tampered" means the row's fields no longer match its
// signature — someone altered the audit trail after the decision was recorded.
// "unsigned" means the row was written with no secret configured. This is the
// read side of the tamper-evidence story: the append-only convention guards the
// engine's own writes; this catches edits made directly to the SQLite file.
func (s *StateStore) VerifyApprovals(secret []byte, pipeline string, n int) ([]ApprovalVerification, error) {
	recs, err := s.ApprovalsForPipeline(pipeline, n)
	if err != nil {
		return nil, err
	}
	out := make([]ApprovalVerification, 0, len(recs))
	for _, r := range recs {
		status := VerifyApprovalRecord(secret, r)
		out = append(out, ApprovalVerification{Record: r, Status: status})
	}
	return out, nil
}

// UnapprovedActions is a compliance query: it returns the distinct gated steps
// for a pipeline that were recorded in the audit log but never received an
// `approve` decision (only skip/timeout/quorum_fail). A non-empty result means a
// gated action lacks a matching approval — exactly the Art. 5(2)/30
// accountability check.
//
// Implementation note: draftcat has no separate "actions that ran" table — the
// audit log IS the record of gated decisions — so an unapproved action is a
// step present in action_approvals with no approve row. This is the defensible
// reading of the spec given the schema.
func (s *StateStore) UnapprovedActions(pipeline string) ([]string, error) {
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT DISTINCT step FROM action_approvals
		 WHERE pipeline=? AND step NOT IN (
		     SELECT step FROM action_approvals WHERE pipeline=? AND decision='approve'
		 ) ORDER BY step`,
		pipeline, pipeline,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var step string
		if err := rows.Scan(&step); err != nil {
			return nil, err
		}
		out = append(out, step)
	}
	return out, rows.Err()
}

// --- Pending approvals (crash/restart durability) ---
//
// An approval gate used to exist only inside an in-process poll loop: the
// engine sent the draft, blocked on a ticker, and wrote to action_approvals
// only once a decision arrived. If the process restarted while a gate was open
// — a redeploy, an OOM, a VPS reboot — the open gate left no trace at all. The
// operator saw a live-looking message with buttons, the run was gone, and
// UnapprovedActions could not see the hole because nothing was ever written.
//
// These three calls make the gate durable: a row is written BEFORE the draft is
// sent, resolved when a decision arrives, and reconciled to `interrupted` on
// the next boot if neither happened. The outcome of every gate is therefore
// always knowable, even the ones that were cut off mid-flight.

// PendingApproval is one approval gate that was open when the process stopped.
type PendingApproval struct {
	ID          int64
	Pipeline    string
	Step        string
	PayloadHash string
	QuorumN     int
	OpenedAt    time.Time
	ExpiresAt   time.Time
}

// BeginApproval records an approval gate as open and returns its row id. Called
// immediately BEFORE the draft goes out to the operator channel, so a crash in
// the window between sending and deciding is still visible afterwards. Like the
// audit table it stores only the sha256 of the draft, never the draft itself.
func (s *StateStore) BeginApproval(pipeline, step, payloadHash string, quorumN int, openedAt, expiresAt time.Time) (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	res, err := s.db.ExecContext(context.Background(),
		`INSERT INTO pending_approvals (pipeline, step, payload_hash, quorum_n, opened_at, expires_at, status)
		 VALUES (?, ?, ?, ?, ?, ?, 'pending')`,
		pipeline, step, payloadHash, quorumN, openedAt.Unix(), expiresAt.Unix(),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ResolveApproval closes an open gate once a terminal decision was reached.
// A zero id is a no-op so callers need not special-case a store-less run.
func (s *StateStore) ResolveApproval(id int64) error {
	if s == nil || s.db == nil || id == 0 {
		return nil
	}
	_, err := s.db.ExecContext(context.Background(),
		`UPDATE pending_approvals SET status='resolved' WHERE id=? AND status='pending'`, id)
	return err
}

// InterruptedApprovals returns every gate still marked pending — by definition
// gates that were open when the process last stopped, since a live run resolves
// its own row. Call once on boot, before the engine starts.
func (s *StateStore) InterruptedApprovals() ([]PendingApproval, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT id, pipeline, step, payload_hash, quorum_n, opened_at, expires_at
		   FROM pending_approvals WHERE status='pending' ORDER BY opened_at`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PendingApproval
	for rows.Next() {
		var p PendingApproval
		var opened, expires int64
		if err := rows.Scan(&p.ID, &p.Pipeline, &p.Step, &p.PayloadHash, &p.QuorumN, &opened, &expires); err != nil {
			return nil, err
		}
		p.OpenedAt = time.Unix(opened, 0)
		p.ExpiresAt = time.Unix(expires, 0)
		out = append(out, p)
	}
	return out, rows.Err()
}

// OpenApprovals returns the gates currently waiting on a human, oldest first.
// Same rows as InterruptedApprovals — the difference is who is asking: the
// reconciler asks at boot, when "still pending" means "orphaned"; the
// operator's /pending command and `draftcat pending` ask while the engine is
// live, when it means "waiting on me". Either way the answer is the table.
func (s *StateStore) OpenApprovals() ([]PendingApproval, error) {
	return s.InterruptedApprovals()
}

// MarkInterrupted flips a pending gate to `interrupted`, the terminal state for
// "the process died before the operator decided". The caller is expected to
// also write an audit row so the compliance queries see it.
func (s *StateStore) MarkInterrupted(id int64) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(context.Background(),
		`UPDATE pending_approvals SET status='interrupted' WHERE id=? AND status='pending'`, id)
	return err
}

// ToolAction is the durable state machine behind an execution permit.
type ToolAction struct {
	ActionID    string
	Tool        string
	Agent       string
	RunID       string
	ArgsHash    string
	PolicyHash  string
	BindingHash string
	Status      string
	Decision    string
	Reason      string
	DecidedBy   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	ExpiresAt   time.Time
	ConsumedAt  time.Time
}

func scanToolAction(scan func(...interface{}) error) (ToolAction, error) {
	var a ToolAction
	var created, updated, expires, consumed int64
	err := scan(&a.ActionID, &a.Tool, &a.Agent, &a.RunID, &a.ArgsHash, &a.PolicyHash,
		&a.BindingHash, &a.Status, &a.Decision, &a.Reason, &a.DecidedBy,
		&created, &updated, &expires, &consumed)
	if err != nil {
		return a, err
	}
	a.CreatedAt, a.UpdatedAt, a.ExpiresAt = time.Unix(created, 0), time.Unix(updated, 0), time.Unix(expires, 0)
	if consumed > 0 {
		a.ConsumedAt = time.Unix(consumed, 0)
	}
	return a, nil
}

const toolActionColumns = `action_id, tool, agent, run_id, args_hash, policy_hash,
	 binding_hash, status, decision, reason, decided_by, created_at, updated_at, expires_at, consumed_at`

// ReserveToolAction atomically creates an action identity or returns the
// existing record for an idempotent retry. A mismatched binding is an error.
func (s *StateStore) ReserveToolAction(a ToolAction) (ToolAction, bool, error) {
	if s == nil || s.db == nil {
		return a, true, nil
	}
	res, err := s.db.ExecContext(context.Background(),
		`INSERT OR IGNORE INTO tool_actions
		 (action_id, tool, agent, run_id, args_hash, policy_hash, binding_hash, status,
		  decision, reason, decided_by, created_at, updated_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', '', '', '', ?, ?, ?)`,
		a.ActionID, a.Tool, a.Agent, a.RunID, a.ArgsHash, a.PolicyHash, a.BindingHash,
		a.CreatedAt.Unix(), a.UpdatedAt.Unix(), a.ExpiresAt.Unix())
	if err != nil {
		return ToolAction{}, false, err
	}
	n, _ := res.RowsAffected()
	existing, err := s.ToolAction(a.ActionID)
	if err != nil {
		return ToolAction{}, false, err
	}
	if existing.BindingHash != a.BindingHash {
		return existing, false, fmt.Errorf("action_id %q is already bound to different action data", a.ActionID)
	}
	return existing, n == 1, nil
}

// ToolAction returns one durable permit state.
func (s *StateStore) ToolAction(id string) (ToolAction, error) {
	if s == nil || s.db == nil {
		return ToolAction{}, sql.ErrNoRows
	}
	row := s.db.QueryRowContext(context.Background(),
		`SELECT `+toolActionColumns+` FROM tool_actions WHERE action_id=?`, id)
	return scanToolAction(row.Scan)
}

// DecideToolAction transitions a pending action to allowed or denied.
func (s *StateStore) DecideToolAction(id, status, decision, reason, decidedBy string, at time.Time) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(context.Background(),
		`UPDATE tool_actions SET status=?, decision=?, reason=?, decided_by=?, updated_at=?
		 WHERE action_id=? AND status='pending'`, status, decision, reason, decidedBy, at.Unix(), id)
	return err
}

// ExpireToolActions closes pending work that cannot safely resume after a
// restart and allowed permits whose signed validity window has elapsed. A
// still-valid allowed permit remains consumable because its complete binding
// is durable.
func (s *StateStore) ExpireToolActions(at time.Time) error {
	if s == nil || s.db == nil {
		return nil
	}
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(context.Background(),
		`UPDATE tool_actions SET status='expired', decision='deny',
		 reason='process restarted before decision', updated_at=? WHERE status='pending'`, at.Unix()); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err = tx.ExecContext(context.Background(),
		`UPDATE tool_actions SET status='expired', decision='deny',
		 reason='permit expired before consumption', updated_at=?
		 WHERE status='allowed' AND expires_at<=?`, at.Unix(), at.Unix()); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// WebhookAdmission is the durable evidence that an HTTP trigger was accepted.
type WebhookAdmission struct {
	IdempotencyKey string // SHA-256 of the caller key, never its raw value.
	ID             string
	Pipeline       string
	BodyHash       string
	Status         string
	Error          string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// AdmitWebhook atomically reserves a pipeline-scoped retry identity.
func (s *StateStore) AdmitWebhook(a WebhookAdmission) (WebhookAdmission, bool, error) {
	if s == nil || s.db == nil {
		return a, false, fmt.Errorf("state store unavailable")
	}
	res, err := s.db.ExecContext(context.Background(), `INSERT OR IGNORE INTO webhook_admissions
 (id, pipeline, body_hash, idempotency_key, status, created_at, updated_at)
 VALUES (?, ?, ?, ?, 'accepted', ?, ?)`, a.ID, a.Pipeline, a.BodyHash, a.IdempotencyKey, a.CreatedAt.Unix(), a.UpdatedAt.Unix())
	if err != nil {
		return a, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return a, false, err
	}
	var saved WebhookAdmission
	if a.IdempotencyKey == "" {
		saved, err = s.WebhookAdmission(a.ID)
	} else {
		saved, err = s.WebhookAdmissionForKey(a.Pipeline, a.IdempotencyKey)
	}
	if err != nil {
		return saved, false, err
	}
	if saved.Pipeline != a.Pipeline || saved.BodyHash != a.BodyHash {
		return saved, false, fmt.Errorf("idempotency key is already bound to another request body")
	}
	return saved, n == 1, nil
}

func (s *StateStore) WebhookAdmissionForKey(pipeline, key string) (WebhookAdmission, error) {
	if s == nil || s.db == nil {
		return WebhookAdmission{}, sql.ErrNoRows
	}
	return scanWebhookAdmission(s.db.QueryRowContext(context.Background(), `SELECT id, pipeline, body_hash, idempotency_key, status, error_text, created_at, updated_at FROM webhook_admissions WHERE pipeline=? AND idempotency_key=?`, pipeline, key).Scan)
}

// FinishWebhookAdmission records the terminal pipeline outcome.
func (s *StateStore) FinishWebhookAdmission(id, status, errorText string, at time.Time) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(context.Background(),
		`UPDATE webhook_admissions SET status=?, error_text=?, updated_at=? WHERE id=?`,
		status, errorText, at.Unix(), id)
	return err
}

// WebhookAdmission returns the status exposed by the authenticated poll route.
func (s *StateStore) WebhookAdmission(id string) (WebhookAdmission, error) {
	if s == nil || s.db == nil {
		return WebhookAdmission{}, sql.ErrNoRows
	}
	return scanWebhookAdmission(s.db.QueryRowContext(context.Background(), `SELECT id, pipeline, body_hash, idempotency_key, status, error_text, created_at, updated_at FROM webhook_admissions WHERE id=?`, id).Scan)
}

func scanWebhookAdmission(scan func(...interface{}) error) (WebhookAdmission, error) {
	var a WebhookAdmission
	var created, updated int64
	err := scan(&a.ID, &a.Pipeline, &a.BodyHash, &a.IdempotencyKey, &a.Status, &a.Error, &created, &updated)
	if err != nil {
		return a, err
	}
	a.CreatedAt, a.UpdatedAt = time.Unix(created, 0), time.Unix(updated, 0)
	return a, nil
}

// InterruptWebhookAdmissions makes accepted work visible after a restart.
func (s *StateStore) InterruptWebhookAdmissions(at time.Time) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(context.Background(),
		`UPDATE webhook_admissions SET status='interrupted', error_text='process restarted before completion', updated_at=?
		 WHERE status IN ('accepted','running')`, at.Unix())
	return err
}

// Ping checks whether the state store can serve durable decisions.
func (s *StateStore) Ping(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("state store unavailable")
	}
	return s.db.PingContext(ctx)
}

func (s *StateStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB returns the underlying *sql.DB so plugins (voice, etc.) can create their
// own tables in the same SQLite file and share the same WAL journal.
func (s *StateStore) DB() *sql.DB {
	if s == nil {
		return nil
	}
	return s.db
}

// ApprovalNote is an operator's reason for a decision, bound to the
// decision's receipt ID. Notes are append-only: one per receipt.
type ApprovalNote struct {
	ReceiptID  string
	OperatorID int64
	Reason     string
	NotedAt    time.Time
	Nonce      string
	Signature  string
}

// RecordApprovalNote stores the reason for one decision.
func (s *StateStore) RecordApprovalNote(n ApprovalNote) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("state store unavailable")
	}
	_, err := s.db.ExecContext(context.Background(),
		`INSERT INTO approval_notes (receipt_id, operator_id, reason, noted_at, nonce, signature) VALUES (?, ?, ?, ?, ?, ?)`,
		n.ReceiptID, n.OperatorID, n.Reason, n.NotedAt.Unix(), n.Nonce, n.Signature)
	return err
}

// ApprovalNotes returns the notes for the given receipt IDs, keyed by receipt
// ID. A store created before notes existed has no table and returns none.
func (s *StateStore) ApprovalNotes(receiptIDs []string) (map[string]ApprovalNote, error) {
	out := map[string]ApprovalNote{}
	if s == nil || s.db == nil || len(receiptIDs) == 0 {
		return out, nil
	}
	var exists int
	if err := s.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='approval_notes'`).Scan(&exists); err != nil || exists == 0 {
		return out, err
	}
	args := make([]interface{}, 0, len(receiptIDs))
	marks := make([]string, 0, len(receiptIDs))
	for _, id := range receiptIDs {
		if id == "" {
			continue
		}
		args = append(args, id)
		marks = append(marks, "?")
	}
	if len(args) == 0 {
		return out, nil
	}
	// #nosec G202 -- only "?" placeholders are joined into the query.
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT receipt_id, operator_id, reason, noted_at, nonce, signature FROM approval_notes WHERE receipt_id IN (`+strings.Join(marks, ",")+`)`, args...)
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var n ApprovalNote
		var at int64
		if err := rows.Scan(&n.ReceiptID, &n.OperatorID, &n.Reason, &at, &n.Nonce, &n.Signature); err != nil {
			return out, err
		}
		n.NotedAt = time.Unix(at, 0)
		out[n.ReceiptID] = n
	}
	return out, rows.Err()
}
