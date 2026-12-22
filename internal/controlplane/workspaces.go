package controlplane

// Storage for cloud workspaces (see package workspace): each user's GitHub
// connection, their environments, workspaces and schedules.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/yama-lei/sub2agent/internal/crypto"
)

// ErrNotFound: no such row, or it belongs to another user.
var ErrNotFound = errors.New("controlplane: not found")

const workspaceSchemaSQL = `
CREATE TABLE IF NOT EXISTS github_connections (
	user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	token_enc BLOB NOT NULL,
	info TEXT NOT NULL DEFAULT '{}'
);
CREATE TABLE IF NOT EXISTS workspace_docs (
	kind TEXT NOT NULL,
	id TEXT NOT NULL,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	doc_enc BLOB NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (kind, id)
);
CREATE INDEX IF NOT EXISTS idx_workspace_docs_user ON workspace_docs(kind, user_id, created_at);
`

// GitHubConnection is a user's stored GitHub token and who it signs in.
type GitHubConnection struct {
	Token     string `json:"-"`
	Login     string `json:"login"`
	Name      string `json:"name"`
	Email     string `json:"email"`
	AvatarURL string `json:"avatar_url"`
	ID        int64  `json:"id"`
	Method    string `json:"method"` // "token" or "device"
}

// SetGitHubConnection stores (or replaces) the user's connection.
func (p *SQLiteProvider) SetGitHubConnection(ctx context.Context, userID string, c GitHubConnection) error {
	enc, err := p.box.SealWith([]byte(c.Token), []byte("github:"+userID))
	if err != nil {
		return err
	}
	info, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = p.db.ExecContext(ctx, `INSERT INTO github_connections(user_id, token_enc, info) VALUES(?,?,?)
		ON CONFLICT(user_id) DO UPDATE SET token_enc = excluded.token_enc, info = excluded.info`, userID, enc, string(info))
	return err
}

// GitHubConnectionFor returns the user's connection, or ErrNotFound.
func (p *SQLiteProvider) GitHubConnectionFor(ctx context.Context, userID string) (GitHubConnection, error) {
	var enc []byte
	var info string
	var c GitHubConnection
	err := p.db.QueryRowContext(ctx, `SELECT token_enc, info FROM github_connections WHERE user_id = ?`, userID).Scan(&enc, &info)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal([]byte(info), &c); err != nil {
		return c, err
	}
	tok, err := p.box.OpenWith(enc, []byte("github:"+userID))
	if err != nil {
		return c, err
	}
	c.Token = string(tok)
	return c, nil
}

// DeleteGitHubConnection forgets the user's token.
func (p *SQLiteProvider) DeleteGitHubConnection(ctx context.Context, userID string) error {
	_, err := p.db.ExecContext(ctx, `DELETE FROM github_connections WHERE user_id = ?`, userID)
	return err
}

// Documents are the workspace feature's records (workspaces, environments,
// schedules), kept as encrypted JSON: environment variables may hold what
// their owner would not want readable in a database copy.

func docAAD(kind, id, userID string) []byte { return []byte(kind + "\x00" + id + "\x00" + userID) }

// PutDoc creates or replaces a record. A record never changes owner.
func (p *SQLiteProvider) PutDoc(ctx context.Context, kind, id, userID string, doc []byte) error {
	enc, err := p.box.SealWith(doc, docAAD(kind, id, userID))
	if err != nil {
		return err
	}
	res, err := p.db.ExecContext(ctx, `INSERT INTO workspace_docs(kind, id, user_id, doc_enc, created_at) VALUES(?,?,?,?,?)
		ON CONFLICT(kind, id) DO UPDATE SET doc_enc = excluded.doc_enc WHERE workspace_docs.user_id = excluded.user_id`,
		kind, id, userID, enc, time.Now().UnixNano())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Doc is one stored record.
type Doc struct {
	ID     string
	UserID string
	Body   []byte
}

// Docs lists records of a kind, oldest first: one user's, or everyone's
// when userID is "".
func (p *SQLiteProvider) Docs(ctx context.Context, kind, userID string) ([]Doc, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT id, user_id, doc_enc FROM workspace_docs
		WHERE kind = ? AND (? = '' OR user_id = ?) ORDER BY created_at, id`, kind, userID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Doc
	for rows.Next() {
		var d Doc
		var enc []byte
		if err := rows.Scan(&d.ID, &d.UserID, &enc); err != nil {
			return nil, err
		}
		if d.Body, err = p.box.OpenWith(enc, docAAD(kind, d.ID, d.UserID)); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DeleteDoc removes the user's record.
func (p *SQLiteProvider) DeleteDoc(ctx context.Context, kind, id, userID string) error {
	res, err := p.db.ExecContext(ctx, `DELETE FROM workspace_docs WHERE kind = ? AND id = ? AND user_id = ?`, kind, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// NewDocID is a fresh record ID.
func NewDocID() (string, error) { return crypto.RandomHex(10) }

// PrincipalFor is the principal of a signed-in portal user, for work the
// server does on their behalf. A disabled user has none.
func (p *SQLiteProvider) PrincipalFor(ctx context.Context, userID string) (*Principal, error) {
	var status, agentsRaw, role string
	var budget float64
	err := p.db.QueryRowContext(ctx, `SELECT status, allowed_agents, daily_budget_usd, role FROM users WHERE id = ?`, userID).
		Scan(&status, &agentsRaw, &budget, &role)
	if err != nil || status != "active" {
		return nil, ErrUnauthorized
	}
	var agents []string
	_ = json.Unmarshal([]byte(agentsRaw), &agents)
	return &Principal{UserID: userID, AllowedAgents: agents, DailyBudget: budget, Admin: role == "admin"}, nil
}
