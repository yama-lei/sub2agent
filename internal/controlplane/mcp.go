package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/yama-lei/sub2agent/internal/crypto"
)

// The public MCP endpoint's store: registered clients, what users granted
// them, their tokens, the users' machines and a record of the calls
// (dev-docs/spec.md §13.20).
const mcpSchemaSQL = `
CREATE TABLE IF NOT EXISTS mcp_clients (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	redirect_uris TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS mcp_grants (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	client_id TEXT NOT NULL,
	client_name TEXT NOT NULL,
	access TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	last_used_at INTEGER NOT NULL DEFAULT 0,
	expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_mcp_grants_user ON mcp_grants(user_id, created_at);
CREATE TABLE IF NOT EXISTS mcp_tokens (
	hash TEXT PRIMARY KEY,
	grant_id TEXT NOT NULL REFERENCES mcp_grants(id) ON DELETE CASCADE,
	kind TEXT NOT NULL,
	expires_at INTEGER NOT NULL,
	used_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_mcp_tokens_grant ON mcp_tokens(grant_id);
CREATE TABLE IF NOT EXISTS mcp_machines (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	os TEXT NOT NULL,
	folder TEXT NOT NULL,
	last_seen_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS mcp_calls (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	grant_id TEXT NOT NULL,
	client_name TEXT NOT NULL,
	tool TEXT NOT NULL,
	target TEXT NOT NULL,
	ok INTEGER NOT NULL,
	at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_mcp_calls_user ON mcp_calls(user_id, id);
`

const (
	MCPAccessTTL  = time.Hour
	MCPRefreshTTL = 60 * 24 * time.Hour
	// mcpRefreshGrace is how long a used refresh token still works, for a
	// client that lost the reply.
	mcpRefreshGrace = time.Minute

	mcpUnusedClientTTL = 24 * time.Hour
	mcpMaxUnused       = 500
	mcpCallsKept       = 2000
	mcpCallsTTL        = 30 * 24 * time.Hour
	mcpMaxMachines     = 100
)

var (
	// ErrMCPFull: too many clients registered and never used.
	ErrMCPFull = errors.New("controlplane: too many registered clients")
	// ErrMCPTooManyMachines: the user has too many served folders.
	ErrMCPTooManyMachines = errors.New("controlplane: too many machines; remove some on the Connected apps page")
)

// MCPAccess is what a grant allows. Unknown levels allow nothing.
type MCPAccess struct {
	Agents   string            `json:"agents"`
	Machines map[string]string `json:"machines"`
}

// MCPClient is a dynamically registered OAuth client.
type MCPClient struct {
	ID           string
	Name         string
	RedirectURIs []string
}

// MCPGrant is one client's approval by one user.
type MCPGrant struct {
	ID         string
	UserID     string
	ClientID   string
	ClientName string
	Access     MCPAccess
	CreatedAt  time.Time
	LastUsedAt time.Time
}

// MCPTokens are a fresh pair.
type MCPTokens struct{ Access, Refresh string }

// MCPMachine is one folder on one of the user's computers.
type MCPMachine struct {
	ID         string
	UserID     string
	Name       string
	OS         string
	Folder     string
	LastSeenAt time.Time
}

// MCPCall is one recorded tool call.
type MCPCall struct {
	Client string    `json:"client"`
	Tool   string    `json:"tool"`
	Target string    `json:"target"`
	OK     bool      `json:"ok"`
	At     time.Time `json:"at"`
}

func (p *SQLiteProvider) RegisterMCPClient(ctx context.Context, name string, redirects []string) (MCPClient, error) {
	c := MCPClient{Name: name, RedirectURIs: redirects}
	id, err := crypto.RandomHex(16)
	if err != nil {
		return c, err
	}
	c.ID = "mcp-" + id
	now := time.Now()
	const unused = `NOT EXISTS (SELECT 1 FROM mcp_grants g WHERE g.client_id = mcp_clients.id)`
	if _, err := p.db.ExecContext(ctx, `DELETE FROM mcp_clients WHERE created_at < ? AND `+unused, now.Add(-mcpUnusedClientTTL).Unix()); err != nil {
		return c, err
	}
	raw, err := json.Marshal(redirects)
	if err != nil {
		return c, err
	}
	res, err := p.db.ExecContext(ctx, `INSERT INTO mcp_clients(id, name, redirect_uris, created_at)
		SELECT ?, ?, ?, ? WHERE (SELECT COUNT(*) FROM mcp_clients WHERE `+unused+`) < ?`,
		c.ID, name, string(raw), now.Unix(), mcpMaxUnused)
	if err != nil {
		return c, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return c, ErrMCPFull
	}
	return c, nil
}

func (p *SQLiteProvider) MCPClientByID(ctx context.Context, id string) (MCPClient, error) {
	c := MCPClient{ID: id}
	var raw string
	err := p.db.QueryRowContext(ctx, `SELECT name, redirect_uris FROM mcp_clients WHERE id = ?`, id).Scan(&c.Name, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal([]byte(raw), &c.RedirectURIs)
}

// CreateMCPGrant stores an approval and answers its first tokens.
func (p *SQLiteProvider) CreateMCPGrant(ctx context.Context, g MCPGrant) (string, MCPTokens, error) {
	id, err := crypto.RandomHex(12)
	if err != nil {
		return "", MCPTokens{}, err
	}
	access, err := json.Marshal(g.Access)
	if err != nil {
		return "", MCPTokens{}, err
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return "", MCPTokens{}, err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now()
	if _, err := tx.ExecContext(ctx, `DELETE FROM mcp_grants WHERE expires_at < ?`, now.Unix()); err != nil {
		return "", MCPTokens{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_grants(id, user_id, client_id, client_name, access, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, id, g.UserID, g.ClientID, g.ClientName, string(access), now.Unix(), now.Add(MCPRefreshTTL).Unix()); err != nil {
		return "", MCPTokens{}, err
	}
	t, err := issueMCPTokens(ctx, tx, id, now)
	if err != nil {
		return "", MCPTokens{}, err
	}
	return id, t, tx.Commit()
}

func issueMCPTokens(ctx context.Context, tx *sql.Tx, grantID string, now time.Time) (MCPTokens, error) {
	var t MCPTokens
	if _, err := tx.ExecContext(ctx, `DELETE FROM mcp_tokens WHERE grant_id = ? AND expires_at < ?`, grantID, now.Unix()); err != nil {
		return t, err
	}
	for _, k := range []struct {
		kind, prefix string
		ttl          time.Duration
		to           *string
	}{{"access", "sub_ma_", MCPAccessTTL, &t.Access}, {"refresh", "sub_mr_", MCPRefreshTTL, &t.Refresh}} {
		raw, err := crypto.RandomHex(32)
		if err != nil {
			return t, err
		}
		*k.to = k.prefix + raw
		if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_tokens(hash, grant_id, kind, expires_at) VALUES (?, ?, ?, ?)`,
			crypto.HashAPIKey(*k.to), grantID, k.kind, now.Add(k.ttl).Unix()); err != nil {
			return t, err
		}
	}
	return t, nil
}

const mcpGrantSelect = `SELECT g.id, g.user_id, g.client_id, g.client_name, g.access, g.created_at, g.last_used_at FROM mcp_grants g `

func scanMCPGrant(scan func(...any) error) (MCPGrant, error) {
	var g MCPGrant
	var access string
	var created, used int64
	if err := scan(&g.ID, &g.UserID, &g.ClientID, &g.ClientName, &access, &created, &used); err != nil {
		return g, err
	}
	g.CreatedAt = time.Unix(created, 0)
	if used > 0 {
		g.LastUsedAt = time.Unix(used, 0)
	}
	return g, json.Unmarshal([]byte(access), &g.Access)
}

// MCPGrantByToken is the grant an access token stands for; its user must
// still be active.
func (p *SQLiteProvider) MCPGrantByToken(ctx context.Context, token string) (MCPGrant, error) {
	now := time.Now().Unix()
	g, err := scanMCPGrant(p.db.QueryRowContext(ctx, mcpGrantSelect+`
		JOIN mcp_tokens t ON t.grant_id = g.id JOIN users u ON u.id = g.user_id
		WHERE t.hash = ? AND t.kind = 'access' AND t.expires_at > ? AND u.status = 'active'`, crypto.HashAPIKey(token), now).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return g, ErrUnauthorized
	}
	if err != nil {
		return g, err
	}
	_, err = p.db.ExecContext(ctx, `UPDATE mcp_grants SET last_used_at = ? WHERE id = ?`, now, g.ID)
	return g, err
}

// RefreshMCPTokens trades a refresh token for a new pair. A token that was
// already traded a while ago has leaked or been copied: its grant ends.
func (p *SQLiteProvider) RefreshMCPTokens(ctx context.Context, clientID, refresh string) (MCPTokens, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return MCPTokens{}, err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now()
	hash := crypto.HashAPIKey(refresh)
	var grantID string
	var used int64
	err = tx.QueryRowContext(ctx, `SELECT g.id, t.used_at FROM mcp_tokens t JOIN mcp_grants g ON g.id = t.grant_id JOIN users u ON u.id = g.user_id
		WHERE t.hash = ? AND t.kind = 'refresh' AND t.expires_at > ? AND g.client_id = ? AND u.status = 'active'`,
		hash, now.Unix(), clientID).Scan(&grantID, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return MCPTokens{}, ErrUnauthorized
	}
	if err != nil {
		return MCPTokens{}, err
	}
	if used > 0 && now.Unix()-used > int64(mcpRefreshGrace/time.Second) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM mcp_grants WHERE id = ?`, grantID); err != nil {
			return MCPTokens{}, err
		}
		if err := tx.Commit(); err != nil {
			return MCPTokens{}, err
		}
		return MCPTokens{}, ErrUnauthorized
	}
	if used == 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE mcp_tokens SET used_at = ? WHERE hash = ?`, now.Unix(), hash); err != nil {
			return MCPTokens{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE mcp_grants SET expires_at = ? WHERE id = ?`, now.Add(MCPRefreshTTL).Unix(), grantID); err != nil {
		return MCPTokens{}, err
	}
	t, err := issueMCPTokens(ctx, tx, grantID, now)
	if err != nil {
		return MCPTokens{}, err
	}
	return t, tx.Commit()
}

// MCPGrantOfToken names the grant of either kind of token, for revocation.
func (p *SQLiteProvider) MCPGrantOfToken(ctx context.Context, token string) (userID, grantID string, err error) {
	err = p.db.QueryRowContext(ctx, `SELECT g.user_id, g.id FROM mcp_tokens t JOIN mcp_grants g ON g.id = t.grant_id WHERE t.hash = ?`,
		crypto.HashAPIKey(token)).Scan(&userID, &grantID)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return userID, grantID, err
}

// MCPGrants lists the user's live grants, newest first.
func (p *SQLiteProvider) MCPGrants(ctx context.Context, userID string) ([]MCPGrant, error) {
	rows, err := p.db.QueryContext(ctx, mcpGrantSelect+`WHERE g.user_id = ? AND g.expires_at > ? ORDER BY g.created_at DESC, g.id`, userID, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MCPGrant
	for rows.Next() {
		g, err := scanMCPGrant(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (p *SQLiteProvider) UpdateMCPGrant(ctx context.Context, userID, id string, a MCPAccess) error {
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return oneRow(p.db.ExecContext(ctx, `UPDATE mcp_grants SET access = ? WHERE id = ? AND user_id = ?`, string(raw), id, userID))
}

// DeleteMCPGrant ends a grant and all its tokens.
func (p *SQLiteProvider) DeleteMCPGrant(ctx context.Context, userID, id string) error {
	return oneRow(p.db.ExecContext(ctx, `DELETE FROM mcp_grants WHERE id = ? AND user_id = ?`, id, userID))
}

func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SaveMCPMachine records a machine that connected.
func (p *SQLiteProvider) SaveMCPMachine(ctx context.Context, m MCPMachine) error {
	res, err := p.db.ExecContext(ctx, `INSERT INTO mcp_machines(id, user_id, name, os, folder, last_seen_at)
		SELECT ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM mcp_machines WHERE id = ?) OR (SELECT COUNT(*) FROM mcp_machines WHERE user_id = ?) < ?
		ON CONFLICT(id) DO UPDATE SET name = excluded.name, os = excluded.os, last_seen_at = excluded.last_seen_at WHERE user_id = excluded.user_id`,
		m.ID, m.UserID, m.Name, m.OS, m.Folder, time.Now().Unix(), m.ID, m.UserID, mcpMaxMachines)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrMCPTooManyMachines
	}
	return nil
}

func (p *SQLiteProvider) MCPMachines(ctx context.Context, userID string) ([]MCPMachine, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT id, name, os, folder, last_seen_at FROM mcp_machines WHERE user_id = ? ORDER BY name, folder, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MCPMachine
	for rows.Next() {
		m := MCPMachine{UserID: userID}
		var seen int64
		if err := rows.Scan(&m.ID, &m.Name, &m.OS, &m.Folder, &seen); err != nil {
			return nil, err
		}
		m.LastSeenAt = time.Unix(seen, 0)
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteMCPMachine forgets a machine and takes it out of every grant, so
// that serving the folder again later gives nobody access.
func (p *SQLiteProvider) DeleteMCPMachine(ctx context.Context, userID, id string) error {
	if err := oneRow(p.db.ExecContext(ctx, `DELETE FROM mcp_machines WHERE id = ? AND user_id = ?`, id, userID)); err != nil {
		return err
	}
	grants, err := p.MCPGrants(ctx, userID)
	if err != nil {
		return err
	}
	for _, g := range grants {
		if _, ok := g.Access.Machines[id]; ok {
			delete(g.Access.Machines, id)
			if err := p.UpdateMCPGrant(ctx, userID, g.ID, g.Access); err != nil {
				return fmt.Errorf("take the machine out of a grant: %w", err)
			}
		}
	}
	return nil
}

// RecordMCPCall keeps one tool call.
func (p *SQLiteProvider) RecordMCPCall(ctx context.Context, g MCPGrant, c MCPCall) error {
	res, err := p.db.ExecContext(ctx, `INSERT INTO mcp_calls(user_id, grant_id, client_name, tool, target, ok, at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		g.UserID, g.ID, g.ClientName, c.Tool, c.Target, c.OK, c.At.Unix())
	if err != nil {
		return err
	}
	// Now and then is enough.
	if n, _ := res.LastInsertId(); n%50 != 0 {
		return nil
	}
	_, err = p.db.ExecContext(ctx, `DELETE FROM mcp_calls WHERE at < ? OR (user_id = ? AND id NOT IN (SELECT id FROM mcp_calls WHERE user_id = ? ORDER BY id DESC LIMIT ?))`,
		time.Now().Add(-mcpCallsTTL).Unix(), g.UserID, g.UserID, mcpCallsKept)
	return err
}

// MCPCalls lists the user's newest calls, newest first.
func (p *SQLiteProvider) MCPCalls(ctx context.Context, userID string, limit int) ([]MCPCall, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT client_name, tool, target, ok, at FROM mcp_calls WHERE user_id = ? ORDER BY id DESC LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MCPCall
	for rows.Next() {
		var c MCPCall
		var at int64
		if err := rows.Scan(&c.Client, &c.Tool, &c.Target, &c.OK, &at); err != nil {
			return nil, err
		}
		c.At = time.Unix(at, 0)
		out = append(out, c)
	}
	return slices.Clip(out), rows.Err()
}
