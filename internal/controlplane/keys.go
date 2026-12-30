package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/crypto"
)

var (
	// ErrKeyNotFound: no such key, or not the asker's.
	ErrKeyNotFound = errors.New("controlplane: key not found")
	// ErrKeyNotStored: only the key's hash is kept, because it opens the
	// transcript archive or predates stored keys.
	ErrKeyNotStored = errors.New("controlplane: only this key's hash is kept; make a new one")
)

// APIKeySummary is what a user sees of one of their keys.
type APIKeySummary struct {
	ID         string
	Name       string
	Prefix     string
	CreatedAt  time.Time
	LastUsedAt time.Time
	Sync       bool // it opens the transcript archive (EnableSync)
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
		SELECT id, name, key_prefix, created_at, COALESCE(last_used_at, 0), transcript_dek != '', key_enc IS NOT NULL
		FROM api_keys WHERE user_id = ? AND revoked_at IS NULL ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIKeySummary
	for rows.Next() {
		var k APIKeySummary
		var created, used int64
		if err := rows.Scan(&k.ID, &k.Name, &k.Prefix, &created, &used, &k.Sync, &k.Revealable); err != nil {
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

// RevokeKey revokes userID's own key keyID and forgets its sealed copies.
func (p *SQLiteProvider) RevokeKey(ctx context.Context, userID, keyID string) error {
	res, err := p.db.ExecContext(ctx,
		`UPDATE api_keys SET revoked_at = ?, key_enc = NULL, transcript_dek = '' WHERE id = ? AND user_id = ? AND revoked_at IS NULL`,
		time.Now().Unix(), keyID, userID)
	if err != nil {
		return err
	}
	if c, _ := res.RowsAffected(); c == 0 {
		return ErrKeyNotFound
	}
	return nil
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

// RenameKey renames one of the user's unrevoked keys.
func (p *SQLiteProvider) RenameKey(ctx context.Context, userID, keyID, name string) error {
	res, err := p.db.ExecContext(ctx, `UPDATE api_keys SET name = ? WHERE id = ? AND user_id = ? AND revoked_at IS NULL`,
		name, keyID, userID)
	if err != nil {
		return err
	}
	if c, _ := res.RowsAffected(); c == 0 {
		return ErrKeyNotFound
	}
	return nil
}
