package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// The session history and the portal's usage reports (dev-docs/spec.md
// §3.8). Every filter is a bound parameter; a zero filter field means
// "any".

const reportsSchemaSQL = `
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL,
	account_id TEXT NOT NULL DEFAULT '',
	agent TEXT NOT NULL,
	model TEXT NOT NULL DEFAULT '',
	mode TEXT NOT NULL DEFAULT '',
	project TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'live',
	end_reason TEXT NOT NULL DEFAULT '',
	exit_code INTEGER,
	started_at INTEGER NOT NULL,
	ended_at INTEGER
);
CREATE INDEX IF NOT EXISTS idx_sessions_user_started ON sessions(user_id, started_at);
CREATE INDEX IF NOT EXISTS idx_sessions_started ON sessions(started_at);
CREATE INDEX IF NOT EXISTS idx_usage_created ON usage_logs(created_at);
CREATE INDEX IF NOT EXISTS idx_usage_session ON usage_logs(session_id);
`

// Session end reasons.
const (
	EndExited     = "exited"     // the CLI exited by itself
	EndClosed     = "closed"     // the client left and did not come back
	EndTerminated = "terminated" // an admin stopped it
	EndStopped    = "stopped"    // its user stopped it from the portal
	EndBudget     = "budget"     // its user's daily budget was reached
	EndError      = "error"      // the server gave up on it
	EndRestart    = "restart"    // the server stopped while it ran
)

// SessionStart is what the gateway records when a session starts.
type SessionStart struct {
	ID, UserID, AccountID, Agent, Model, Mode string
	Cwd                                       string // the client's cwd; only its base name is kept
	StartedAt                                 time.Time
}

// RecordSessionStart adds a live row to the session history.
func (p *SQLiteProvider) RecordSessionStart(ctx context.Context, in SessionStart) error {
	if in.StartedAt.IsZero() {
		in.StartedAt = time.Now()
	}
	_, err := p.db.ExecContext(ctx, `INSERT INTO sessions(id, user_id, account_id, agent, model, mode, project, status, started_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, 'live', ?)`,
		in.ID, in.UserID, in.AccountID, in.Agent, in.Model, in.Mode, projectName(in.Cwd), in.StartedAt.Unix())
	return err
}

// RecordSessionEnd ends a live row; an ended one is left as it is.
func (p *SQLiteProvider) RecordSessionEnd(ctx context.Context, id, reason string, exitCode *int) error {
	var code any
	if exitCode != nil {
		code = *exitCode
	}
	_, err := p.db.ExecContext(ctx, `UPDATE sessions SET status = 'ended', end_reason = ?, exit_code = ?, ended_at = ?
		WHERE id = ? AND status = 'live'`, reason, code, time.Now().Unix(), id)
	return err
}

// EndStaleSessions ends the rows an earlier run left live. Only `serve`
// calls it, at start, before it takes sessions.
func (p *SQLiteProvider) EndStaleSessions(ctx context.Context) (int64, error) {
	res, err := p.db.ExecContext(ctx, `UPDATE sessions SET status = 'ended', end_reason = ?, ended_at = ? WHERE status = 'live'`,
		EndRestart, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// projectName is the base name of a client path, Windows or Unix, so the
// history never holds where on the user's disk the project is.
func projectName(cwd string) string {
	cwd = strings.TrimRight(strings.TrimSpace(cwd), `/\`)
	if i := strings.LastIndexAny(cwd, `/\`); i >= 0 {
		cwd = cwd[i+1:]
	}
	if cwd == "" || cwd == "." || strings.HasSuffix(cwd, ":") {
		return ""
	}
	if len(cwd) > 128 {
		cwd = cwd[:128]
	}
	return filepath.Clean(cwd)
}

// SessionFilter selects session history rows.
type SessionFilter struct {
	UserID, Agent string
	Status        string // "", "live" or "ended"
	// Query finds its text in the project, model or session id and, with
	// Owners (the admin view), in the user's or account's name.
	Query         string
	Owners        bool
	Since         time.Time // started, or still running, from then on
	ID            string
	Limit, Offset int
}

// likePattern finds v anywhere, its % and _ taken literally.
func likePattern(v string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(v) + "%"
}

// SessionRow is one session with the usage it reported.
type SessionRow struct {
	ID          string     `json:"id"`
	UserID      string     `json:"user_id"`
	UserName    string     `json:"user_name,omitempty"`
	AccountID   string     `json:"account_id,omitempty"`
	AccountName string     `json:"account_name,omitempty"`
	Agent       string     `json:"agent"`
	Model       string     `json:"model"`
	Mode        string     `json:"mode"`
	Project     string     `json:"project"`
	Status      string     `json:"status"`
	EndReason   string     `json:"end_reason,omitempty"`
	ExitCode    *int       `json:"exit_code,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`
	Attached    *bool      `json:"attached,omitempty"` // admin view of a live session
	proto.UsageTotals
}

func clampPage(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// ListSessions returns the history, newest first, and how many rows
// match in all.
func (p *SQLiteProvider) ListSessions(ctx context.Context, f SessionFilter) ([]SessionRow, int, error) {
	where, args := []string{"1=1"}, []any{}
	if f.UserID != "" {
		where, args = append(where, "s.user_id = ?"), append(args, f.UserID)
	}
	if f.Agent != "" {
		where, args = append(where, "s.agent = ?"), append(args, f.Agent)
	}
	if f.Status != "" {
		where, args = append(where, "s.status = ?"), append(args, f.Status)
	}
	if f.ID != "" {
		where, args = append(where, "s.id = ?"), append(args, f.ID)
	}
	if !f.Since.IsZero() {
		where, args = append(where, "(s.started_at >= ? OR s.status = 'live')"), append(args, f.Since.Unix())
	}
	if f.Query != "" {
		cols := []string{"s.project", "s.model", "s.id"}
		if f.Owners {
			cols = append(cols, "COALESCE(u.name, '')", "COALESCE(a.name, '')")
		}
		var any []string
		for _, c := range cols {
			any, args = append(any, c+` LIKE ? ESCAPE '\'`), append(args, likePattern(f.Query))
		}
		where = append(where, "("+strings.Join(any, " OR ")+")")
	}
	// The page is chosen first, so only its sessions' usage is summed.
	w := ` FROM sessions s
		LEFT JOIN users u ON u.id = s.user_id
		LEFT JOIN accounts a ON a.id = s.account_id
		WHERE ` + strings.Join(where, " AND ")
	var total int
	if err := p.db.QueryRowContext(ctx, `SELECT COUNT(*)`+w, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	limit, offset := clampPage(f.Limit, f.Offset)
	rows, err := p.db.QueryContext(ctx, `
		WITH page AS (
			SELECT s.*, COALESCE(u.name, '') AS user_name, COALESCE(a.name, '') AS account_name`+w+`
			ORDER BY s.started_at DESC, s.id LIMIT ? OFFSET ?)
		SELECT s.id, s.user_id, s.user_name, s.account_id, s.account_name, s.agent, s.model, s.mode, s.project,
			s.status, s.end_reason, s.exit_code, s.started_at, s.ended_at,
			COALESCE(g.turns, 0), COALESCE(g.input_tokens, 0), COALESCE(g.output_tokens, 0),
			COALESCE(g.cache_read, 0), COALESCE(g.cache_create, 0), COALESCE(g.cost_usd, 0)
		FROM page s
		LEFT JOIN (SELECT session_id, SUM(turns) AS turns, SUM(input_tokens) AS input_tokens, SUM(output_tokens) AS output_tokens,
				SUM(cache_read) AS cache_read, SUM(cache_create) AS cache_create, SUM(cost_usd) AS cost_usd
			FROM usage_logs WHERE session_id IN (SELECT id FROM page) GROUP BY session_id) g ON g.session_id = s.id
		ORDER BY s.started_at DESC, s.id`, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []SessionRow{}
	for rows.Next() {
		var r SessionRow
		var code sql.NullInt64
		var started int64
		var ended sql.NullInt64
		if err := rows.Scan(&r.ID, &r.UserID, &r.UserName, &r.AccountID, &r.AccountName, &r.Agent, &r.Model, &r.Mode, &r.Project,
			&r.Status, &r.EndReason, &code, &started, &ended,
			&r.Turns, &r.InputTokens, &r.OutputTokens, &r.CacheRead, &r.CacheCreate, &r.CostUSD); err != nil {
			return nil, 0, err
		}
		if code.Valid {
			c := int(code.Int64)
			r.ExitCode = &c
		}
		r.StartedAt = time.Unix(started, 0).UTC()
		if ended.Valid {
			t := time.Unix(ended.Int64, 0).UTC()
			r.EndedAt = &t
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}

// SessionOwner is the user a recorded session belongs to.
func (p *SQLiteProvider) SessionOwner(ctx context.Context, id string) (string, error) {
	var uid string
	err := p.db.QueryRowContext(ctx, `SELECT user_id FROM sessions WHERE id = ?`, id).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrSessionNotFound
	}
	return uid, err
}

// ErrSessionNotFound: no such session.
var ErrSessionNotFound = errors.New("controlplane: session not found")

// UsageFilter selects usage_logs rows from Since on (zero: all).
type UsageFilter struct {
	UserID, AccountID, Agent, Model string
	SessionID                       string
	Since                           time.Time
	Limit, Offset                   int
}

func (f UsageFilter) where() (string, []any) {
	where, args := []string{"1=1"}, []any{}
	if !f.Since.IsZero() {
		where, args = append(where, "l.created_at >= ?"), append(args, f.Since.Unix())
	}
	for _, c := range []struct{ col, v string }{{"l.user_id", f.UserID}, {"l.account_id", f.AccountID}, {"l.agent", f.Agent}, {"l.model", f.Model}, {"l.session_id", f.SessionID}} {
		if c.v != "" {
			where, args = append(where, c.col+" = ?"), append(args, c.v)
		}
	}
	return strings.Join(where, " AND "), args
}

const usageSums = `COALESCE(SUM(l.turns),0), COALESCE(SUM(l.input_tokens),0), COALESCE(SUM(l.output_tokens),0),
	COALESCE(SUM(l.cache_read),0), COALESCE(SUM(l.cache_create),0), COALESCE(SUM(l.cost_usd),0)`

func scanTotals(t *proto.UsageTotals) []any {
	return []any{&t.Turns, &t.InputTokens, &t.OutputTokens, &t.CacheRead, &t.CacheCreate, &t.CostUSD}
}

// UsageRecord is one usage_logs row.
type UsageRecord struct {
	ID          string    `json:"id"`
	CreatedAt   time.Time `json:"created_at"`
	SessionID   string    `json:"session_id"`
	UserID      string    `json:"user_id,omitempty"`
	UserName    string    `json:"user_name,omitempty"`
	AccountID   string    `json:"account_id,omitempty"`
	AccountName string    `json:"account_name,omitempty"`
	Agent       string    `json:"agent"`
	Model       string    `json:"model"`
	proto.UsageTotals
}

// UsageRecords lists rows, newest first, and how many match in all.
// Limit is capped at max (the portal pages at 200, the CSV at 10 000).
func (p *SQLiteProvider) UsageRecords(ctx context.Context, f UsageFilter, max int) ([]UsageRecord, int, error) {
	w, args := f.where()
	var total int
	if err := p.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_logs l WHERE `+w, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	limit, offset := f.Limit, f.Offset
	if limit <= 0 {
		limit = 50
	}
	if limit > max {
		limit = max
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := p.db.QueryContext(ctx, `
		SELECT l.id, l.created_at, l.session_id, l.user_id, COALESCE(u.name, ''), l.account_id, COALESCE(a.name, ''), l.agent, l.model,
			l.turns, l.input_tokens, l.output_tokens, l.cache_read, l.cache_create, l.cost_usd
		FROM usage_logs l
		LEFT JOIN users u ON u.id = l.user_id
		LEFT JOIN accounts a ON a.id = l.account_id
		WHERE `+w+` ORDER BY l.created_at DESC, l.id LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []UsageRecord{}
	for rows.Next() {
		var r UsageRecord
		var at int64
		if err := rows.Scan(&r.ID, &at, &r.SessionID, &r.UserID, &r.UserName, &r.AccountID, &r.AccountName, &r.Agent, &r.Model,
			&r.Turns, &r.InputTokens, &r.OutputTokens, &r.CacheRead, &r.CacheCreate, &r.CostUSD); err != nil {
			return nil, 0, err
		}
		r.CreatedAt = time.Unix(at, 0).UTC()
		out = append(out, r)
	}
	return out, total, rows.Err()
}

// UsageUser is one user's totals; UsageAccount one account's.
type UsageUser struct {
	UserID string `json:"user_id"`
	Name   string `json:"name"`
	proto.UsageTotals
}

type UsageAccount struct {
	AccountID string `json:"account_id"`
	Name      string `json:"name"`
	Agent     string `json:"agent"`
	proto.UsageTotals
}

// UsageSummary totals a filter's rows: all of them, by UTC day (only days
// with rows), by agent and model, by user and by account; costliest
// first, then most turns.
type UsageSummary struct {
	Totals   proto.UsageTotals            `json:"totals"`
	ByDay    map[string]proto.UsageTotals `json:"-"`
	Models   []proto.UsageModel           `json:"models"`
	Users    []UsageUser                  `json:"users,omitempty"`
	Accounts []UsageAccount               `json:"accounts,omitempty"`
}

// SummarizeUsage totals the rows f selects. byOwner adds the per-user and
// per-account totals (the admin view).
func (p *SQLiteProvider) SummarizeUsage(ctx context.Context, f UsageFilter, byOwner bool) (UsageSummary, error) {
	w, args := f.where()
	out := UsageSummary{ByDay: map[string]proto.UsageTotals{}, Models: []proto.UsageModel{}}
	if err := p.db.QueryRowContext(ctx, `SELECT `+usageSums+` FROM usage_logs l WHERE `+w, args...).Scan(scanTotals(&out.Totals)...); err != nil {
		return out, err
	}
	err := p.eachRow(ctx, `SELECT strftime('%Y-%m-%d', l.created_at, 'unixepoch') AS day, `+usageSums+`
		FROM usage_logs l WHERE `+w+` GROUP BY day`, args, func(rows *sql.Rows) error {
		var d string
		var t proto.UsageTotals
		if err := rows.Scan(append([]any{&d}, scanTotals(&t)...)...); err != nil {
			return err
		}
		out.ByDay[d] = t
		return nil
	})
	if err != nil {
		return out, err
	}
	err = p.eachRow(ctx, `SELECT l.agent, l.model, `+usageSums+` FROM usage_logs l WHERE `+w+`
		GROUP BY l.agent, l.model ORDER BY SUM(l.cost_usd) DESC, SUM(l.turns) DESC, l.agent, l.model`, args, func(rows *sql.Rows) error {
		var m proto.UsageModel
		if err := rows.Scan(append([]any{&m.Agent, &m.Model}, scanTotals(&m.UsageTotals)...)...); err != nil {
			return err
		}
		out.Models = append(out.Models, m)
		return nil
	})
	if err != nil || !byOwner {
		return out, err
	}
	out.Users, out.Accounts = []UsageUser{}, []UsageAccount{}
	err = p.eachRow(ctx, `SELECT l.user_id, COALESCE(u.name, ''), `+usageSums+` FROM usage_logs l LEFT JOIN users u ON u.id = l.user_id
		WHERE `+w+` GROUP BY l.user_id ORDER BY SUM(l.cost_usd) DESC, SUM(l.turns) DESC, l.user_id`, args, func(rows *sql.Rows) error {
		var u UsageUser
		if err := rows.Scan(append([]any{&u.UserID, &u.Name}, scanTotals(&u.UsageTotals)...)...); err != nil {
			return err
		}
		out.Users = append(out.Users, u)
		return nil
	})
	if err != nil {
		return out, err
	}
	err = p.eachRow(ctx, `SELECT l.account_id, COALESCE(a.name, ''), l.agent, `+usageSums+` FROM usage_logs l LEFT JOIN accounts a ON a.id = l.account_id
		WHERE `+w+` GROUP BY l.account_id ORDER BY SUM(l.cost_usd) DESC, SUM(l.turns) DESC, l.account_id`, args, func(rows *sql.Rows) error {
		var a UsageAccount
		if err := rows.Scan(append([]any{&a.AccountID, &a.Name, &a.Agent}, scanTotals(&a.UsageTotals)...)...); err != nil {
			return err
		}
		out.Accounts = append(out.Accounts, a)
		return nil
	})
	return out, err
}

func (p *SQLiteProvider) eachRow(ctx context.Context, q string, args []any, fn func(*sql.Rows) error) error {
	rows, err := p.db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Counts is the overview's head count.
type Counts struct {
	Users       int `json:"users"`
	ActiveUsers int `json:"active_users"`
	Admins      int `json:"admins"`
	Keys        int `json:"keys"`
}

// CountUsers counts users and unrevoked keys.
func (p *SQLiteProvider) CountUsers(ctx context.Context) (Counts, error) {
	var c Counts
	err := p.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(status = 'active'), 0), COALESCE(SUM(role = 'admin'), 0) FROM users`).
		Scan(&c.Users, &c.ActiveUsers, &c.Admins)
	if err != nil {
		return c, err
	}
	err = p.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_keys k JOIN users u ON u.id = k.user_id WHERE k.revoked_at IS NULL`).Scan(&c.Keys)
	return c, err
}
