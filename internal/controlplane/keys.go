package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/bayma888/sub2agent/internal/crypto"
)

var (
	// ErrKeyNotFound: no such key, or not the asker's.
	ErrKeyNotFound = errors.New("controlplane: key not found")
	// ErrKeyNotStored: the key predates stored keys; only its hash is kept.
	ErrKeyNotStored = errors.New("controlplane: this key was made before keys were kept; make a new one")
	// ErrLastKey: a user keeps at least one working key.
	ErrLastKey = errors.New("controlplane: that is your last key; make another first")
)

// APIKeySummary is what a user sees of one of their keys.
type APIKeySummary struct {
	ID         string
	Name       string
	Prefix     string
	CreatedAt  time.Time
	LastUsedAt time.Time
	Revealable bool // the key itself is kept (sealed) and can be shown again
}

// CreateKey mints an API key for userID. Its SHA-256 authenticates it; a
// copy sealed with the master key lets its owner see it again in the
// portal, so they can set it up on another machine.
func (p *SQLiteProvider) CreateKey(ctx context.Context, userID, name string) (id, raw string, err error) {
	id, err = crypto.RandomHex(8)
	if err != nil {
		return "", "", err
	}
	raw, prefix, hash, err := crypto.GenerateAPIKey()
	if err != nil {
		return "", "", err
	}
	enc, err := p.box.Seal([]byte(raw))
	if err != nil {
		return "", "", err
	}
	name = strings.TrimSpace(name)
	if len(name) > 64 {
		name = name[:64]
	}
	res, err := p.db.ExecContext(ctx,
		`INSERT INTO api_keys(id, user_id, name, key_prefix, key_hash, key_enc, created_at)
		 SELECT ?, id, ?, ?, ?, ?, ? FROM users WHERE id = ?`,
		id, name, prefix, hash, enc, time.Now().Unix(), userID)
	if err != nil {
		return "", "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", "", errors.New("controlplane: no such user")
	}
	return id, raw, nil
}

// ListKeys lists userID's working (unrevoked) keys, oldest first.
func (p *SQLiteProvider) ListKeys(ctx context.Context, userID string) ([]APIKeySummary, error) {
	rows, err := p.db.QueryContext(ctx, `
		SELECT id, name, key_prefix, created_at, COALESCE(last_used_at, 0), key_enc IS NOT NULL
		FROM api_keys WHERE user_id = ? AND revoked_at IS NULL ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIKeySummary
	for rows.Next() {
		var k APIKeySummary
		var created, used int64
		if err := rows.Scan(&k.ID, &k.Name, &k.Prefix, &created, &used, &k.Revealable); err != nil {
			return nil, err
		}
		k.CreatedAt = time.Unix(created, 0)
		if used > 0 {
			k.LastUsedAt = time.Unix(used, 0)
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// RevealKey opens userID's own key keyID.
func (p *SQLiteProvider) RevealKey(ctx context.Context, userID, keyID string) (string, error) {
	var enc []byte
	err := p.db.QueryRowContext(ctx,
		`SELECT key_enc FROM api_keys WHERE id = ? AND user_id = ? AND revoked_at IS NULL`, keyID, userID).Scan(&enc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrKeyNotFound
	}
	if err != nil {
		return "", err
	}
	if len(enc) == 0 {
		return "", ErrKeyNotStored
	}
	b, err := p.box.Open(enc)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// RevokeKey revokes userID's own key keyID and forgets its sealed copy.
// It refuses the user's last working key.
func (p *SQLiteProvider) RevokeKey(ctx context.Context, userID, keyID string) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM api_keys WHERE user_id = ? AND revoked_at IS NULL`, userID).Scan(&n); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE api_keys SET revoked_at = ?, key_enc = NULL WHERE id = ? AND user_id = ? AND revoked_at IS NULL AND ? > 1`,
		time.Now().Unix(), keyID, userID, n)
	if err != nil {
		return err
	}
	if c, _ := res.RowsAffected(); c == 0 {
		var mine int
		_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_keys WHERE id = ? AND user_id = ? AND revoked_at IS NULL`,
			keyID, userID).Scan(&mine)
		if mine == 1 {
			return ErrLastKey
		}
		return ErrKeyNotFound
	}
	return tx.Commit()
}

// User returns one user's metadata.
func (p *SQLiteProvider) User(ctx context.Context, id string) (UserSummary, error) {
	users, err := p.ListUsers(ctx)
	if err != nil {
		return UserSummary{}, err
	}
	for _, u := range users {
		if u.ID == id {
			return u, nil
		}
	}
	return UserSummary{}, ErrUnauthorized
}
