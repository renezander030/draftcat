package state

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ToolGrant is an operator's standing approval for a bounded number of calls
// of one tool until it expires.
type ToolGrant struct {
	GrantID   string
	Tool      string
	Agent     string // "" = any agent
	GrantedBy int64
	GrantedAt time.Time
	ExpiresAt time.Time
	MaxUses   int
	Uses      int
	RevokedAt time.Time
	RevokedBy int64
	// Scope narrows the grant to calls whose arguments match: each key names
	// an argument and its value a glob the argument must match. Empty = any
	// arguments the tool's rule allows.
	Scope map[string]string
	// ArgsHash narrows the grant to calls with exactly these arguments (the
	// gate's argument hash). Empty = any arguments.
	ArgsHash string
}

const toolGrantColumns = `grant_id, tool, agent, granted_by, granted_at, expires_at, max_uses, uses, revoked_at, revoked_by, arg_scope, args_hash`

func scanToolGrant(scan func(...interface{}) error) (ToolGrant, error) {
	var g ToolGrant
	var granted, expires, revoked int64
	var scope string
	if err := scan(&g.GrantID, &g.Tool, &g.Agent, &g.GrantedBy, &granted, &expires, &g.MaxUses, &g.Uses, &revoked, &g.RevokedBy, &scope, &g.ArgsHash); err != nil {
		return ToolGrant{}, err
	}
	if scope != "" {
		if err := json.Unmarshal([]byte(scope), &g.Scope); err != nil {
			return ToolGrant{}, fmt.Errorf("grant %s: unreadable argument scope: %w", g.GrantID, err)
		}
	}
	g.GrantedAt, g.ExpiresAt = time.Unix(granted, 0), time.Unix(expires, 0)
	if revoked != 0 {
		g.RevokedAt = time.Unix(revoked, 0)
	}
	return g, nil
}

// CreateToolGrant stores a new grant.
func (s *StateStore) CreateToolGrant(g ToolGrant) error {
	if s == nil || s.db == nil {
		return ErrNoStore
	}
	scope := ""
	if len(g.Scope) > 0 {
		b, err := json.Marshal(g.Scope)
		if err != nil {
			return err
		}
		scope = string(b)
	}
	_, err := s.db.ExecContext(context.Background(),
		`INSERT INTO tool_grants (grant_id, tool, agent, granted_by, granted_at, expires_at, max_uses, arg_scope, args_hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		g.GrantID, g.Tool, g.Agent, g.GrantedBy, g.GrantedAt.Unix(), g.ExpiresAt.Unix(), g.MaxUses, scope, g.ArgsHash)
	return err
}

// UseToolGrant takes one use of a live grant that covers this tool and agent,
// was issued by one of operators and that covers accepts (nil accepts any),
// the one expiring first, and returns it with the use counted. The use is
// taken in one conditional update, so two calls cannot share the last use. ok
// is false when no grant covers the call; with no operators, none does.
func (s *StateStore) UseToolGrant(tool, agent string, operators []int64, now time.Time, covers func(ToolGrant) bool) (ToolGrant, bool, error) {
	if s == nil || s.db == nil {
		return ToolGrant{}, false, ErrNoStore
	}
	if len(operators) == 0 {
		return ToolGrant{}, false, nil
	}
	args := []interface{}{tool, agent, now.Unix()}
	for _, id := range operators {
		args = append(args, id)
	}
	by := strings.TrimSuffix(strings.Repeat("?,", len(operators)), ",")
	for attempt := 0; attempt < 3; attempt++ {
		g, found, err := s.firstToolGrant(by, args, covers)
		if err != nil || !found {
			return ToolGrant{}, false, err
		}
		res, err := s.db.ExecContext(context.Background(),
			`UPDATE tool_grants SET uses = uses + 1
			 WHERE grant_id = ? AND uses = ? AND revoked_at = 0 AND expires_at > ? AND uses < max_uses`,
			g.GrantID, g.Uses, now.Unix())
		if err != nil {
			return ToolGrant{}, false, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			g.Uses++
			return g, true, nil
		}
		// Another call took that use first; look again.
	}
	return ToolGrant{}, false, nil
}

// firstToolGrant is the live grant, expiring first, that covers accepts.
func (s *StateStore) firstToolGrant(by string, args []interface{}, covers func(ToolGrant) bool) (ToolGrant, bool, error) {
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT `+toolGrantColumns+` FROM tool_grants
		 WHERE tool = ? AND (agent = '' OR agent = ?) AND revoked_at = 0 AND expires_at > ? AND uses < max_uses
		 AND granted_by IN (`+by+`)
		 ORDER BY expires_at, grant_id`, args...)
	if err != nil {
		return ToolGrant{}, false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		g, err := scanToolGrant(rows.Scan)
		if err != nil {
			return ToolGrant{}, false, err
		}
		if covers == nil || covers(g) {
			return g, true, nil
		}
	}
	return ToolGrant{}, false, rows.Err()
}

// ToolGrants lists grants, newest first; live only unless all.
func (s *StateStore) ToolGrants(now time.Time, all bool) ([]ToolGrant, error) {
	if s == nil || s.db == nil {
		return nil, ErrNoStore
	}
	q := `SELECT ` + toolGrantColumns + ` FROM tool_grants`
	var args []interface{}
	if !all {
		q += ` WHERE revoked_at = 0 AND expires_at > ? AND uses < max_uses`
		args = append(args, now.Unix())
	}
	rows, err := s.db.QueryContext(context.Background(), q+` ORDER BY granted_at DESC, grant_id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ToolGrant
	for rows.Next() {
		g, err := scanToolGrant(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// RevokeToolGrant ends a grant now. ok is false when no live grant has that id.
func (s *StateStore) RevokeToolGrant(id string, by int64, now time.Time) (bool, error) {
	if s == nil || s.db == nil {
		return false, ErrNoStore
	}
	res, err := s.db.ExecContext(context.Background(),
		`UPDATE tool_grants SET revoked_at = ?, revoked_by = ? WHERE grant_id = ? AND revoked_at = 0`, now.Unix(), by, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}
