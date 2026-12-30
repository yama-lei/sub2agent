package controlplane

import (
	"context"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"

	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/password"
)

// The key of a user's transcript archive (dev-docs/spec.md §7.2) is random
// and only ever stored wrapped: once per login key that syncs, by a key
// derived from that login key, and once by the portal password, which is how
// another login gets it. The server keeps neither secret.

var (
	// ErrSyncOff: the login key does not sync.
	ErrSyncOff = errors.New("controlplane: cloud sync is off for this login")
	// ErrSyncElsewhere: the password was reset, so only a login that still
	// syncs can open the archive.
	ErrSyncElsewhere = errors.New("controlplane: the password was reset, and only a login that already syncs can open the archive")
)

// EnableSync gives the login key keyID, whose secret is raw, access to its
// user's transcript archive. pw is the user's portal password, which the
// caller has verified. From then on only the key's hash is kept: a copy the
// server could open would open the archive too.
func (p *SQLiteProvider) EnableSync(ctx context.Context, userID, keyID, raw, pw string) error {
	salt, err := p.transcriptSalt(ctx, userID)
	if err != nil {
		return err
	}
	byPassword, err := crypto.NewBox(password.DeriveKey(pw, salt))
	if err != nil {
		return err
	}
	byLogin, err := loginBox(keyID, raw)
	if err != nil {
		return err
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var own, shared string
	var gen, others int
	err = tx.QueryRowContext(ctx, `
		SELECT k.transcript_dek, u.transcript_dek, u.transcript_gen,
			(SELECT COUNT(*) FROM api_keys o WHERE o.user_id = u.id AND o.revoked_at IS NULL AND o.transcript_dek != '')
		FROM api_keys k JOIN users u ON u.id = k.user_id
		WHERE k.id = ? AND k.user_id = ? AND k.key_hash = ? AND k.revoked_at IS NULL`,
		keyID, userID, crypto.HashAPIKey(raw)).Scan(&own, &shared, &gen, &others)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrKeyNotFound
	}
	if err != nil {
		return err
	}
	dek, err := unwrapDEK(byLogin, userID, own)
	if err != nil {
		dek, err = unwrapDEK(byPassword, userID, shared)
	}
	if err != nil {
		if others > 0 {
			return ErrSyncElsewhere
		}
		// Nothing opens the old archive any more: a new one starts.
		dek = make([]byte, crypto.KeySize)
		if _, err := rand.Read(dek); err != nil {
			return err
		}
		gen++
	}
	if own, err = wrapDEK(byLogin, userID, dek); err != nil {
		return err
	}
	if shared, err = wrapDEK(byPassword, userID, dek); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET transcript_dek = ?, transcript_gen = ? WHERE id = ?`, shared, gen, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE api_keys SET transcript_dek = ?, key_enc = NULL WHERE id = ?`, own, keyID); err != nil {
		return err
	}
	return tx.Commit()
}

// DisableSync takes the archive away from userID's login key keyID.
func (p *SQLiteProvider) DisableSync(ctx context.Context, userID, keyID string) error {
	res, err := p.db.ExecContext(ctx,
		`UPDATE api_keys SET transcript_dek = '' WHERE id = ? AND user_id = ? AND revoked_at IS NULL`, keyID, userID)
	if err != nil {
		return err
	}
	if c, _ := res.RowsAffected(); c == 0 {
		return ErrKeyNotFound
	}
	return nil
}

// TranscriptDEK opens the archive key of userID with one of their login
// keys, and returns it with the archive generation it belongs to.
func (p *SQLiteProvider) TranscriptDEK(ctx context.Context, userID, keyID, raw string) ([]byte, int, error) {
	var wrapped string
	var gen int
	err := p.db.QueryRowContext(ctx, `
		SELECT k.transcript_dek, u.transcript_gen FROM api_keys k JOIN users u ON u.id = k.user_id
		WHERE k.id = ? AND k.user_id = ? AND k.revoked_at IS NULL`, keyID, userID).Scan(&wrapped, &gen)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, ErrKeyNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	if wrapped == "" {
		return nil, 0, ErrSyncOff
	}
	box, err := loginBox(keyID, raw)
	if err != nil {
		return nil, 0, err
	}
	dek, err := unwrapDEK(box, userID, wrapped)
	return dek, gen, err
}

// RewrapTranscriptKey moves the password's copy of userID's archive key to a
// new password. Login keys have their own copies and notice nothing.
func (p *SQLiteProvider) RewrapTranscriptKey(ctx context.Context, userID, oldPw, newPw string) error {
	salt, err := p.transcriptSalt(ctx, userID)
	if err != nil {
		return err
	}
	var wrapped string
	if err := p.db.QueryRowContext(ctx, `SELECT transcript_dek FROM users WHERE id = ?`, userID).Scan(&wrapped); err != nil {
		return err
	}
	if wrapped == "" {
		return nil
	}
	box, err := crypto.NewBox(password.DeriveKey(oldPw, salt))
	if err != nil {
		return err
	}
	dek, err := unwrapDEK(box, userID, wrapped)
	if err != nil {
		return p.ResetTranscriptKey(ctx, userID)
	}
	if box, err = crypto.NewBox(password.DeriveKey(newPw, salt)); err != nil {
		return err
	}
	if wrapped, err = wrapDEK(box, userID, dek); err != nil {
		return err
	}
	return p.updateUser(ctx, userID, `transcript_dek = ?`, wrapped)
}

// ResetTranscriptKey drops the password's copy of userID's archive key, for
// a password set without the old one. Login keys that sync still open the
// archive, and one of them can give it to the new password (EnableSync);
// whoever reset the password cannot.
func (p *SQLiteProvider) ResetTranscriptKey(ctx context.Context, userID string) error {
	return p.updateUser(ctx, userID, `transcript_dek = ''`)
}

// transcriptSalt returns the salt of the key userID's password derives,
// creating it on first use.
func (p *SQLiteProvider) transcriptSalt(ctx context.Context, userID string) ([]byte, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	if _, err := p.db.ExecContext(ctx, `UPDATE users SET transcript_salt = ? WHERE id = ? AND transcript_salt = ''`,
		base64.StdEncoding.EncodeToString(salt), userID); err != nil {
		return nil, err
	}
	var enc string
	err := p.db.QueryRowContext(ctx, `SELECT transcript_salt FROM users WHERE id = ?`, userID).Scan(&enc)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(enc)
}

// loginBox wraps the archive key for one login key.
func loginBox(keyID, raw string) (*crypto.Box, error) {
	key, err := hkdf.Key(sha256.New, []byte(raw), nil, "sub2agent-transcript-login:"+keyID, crypto.KeySize)
	if err != nil {
		return nil, err
	}
	return crypto.NewBox(key)
}

func dekAAD(userID string) []byte { return []byte("sub2agent-transcript-dek:" + userID) }

func wrapDEK(box *crypto.Box, userID string, dek []byte) (string, error) {
	sealed, err := box.SealWith(dek, dekAAD(userID))
	return base64.StdEncoding.EncodeToString(sealed), err
}

func unwrapDEK(box *crypto.Box, userID, wrapped string) ([]byte, error) {
	sealed, err := base64.StdEncoding.DecodeString(wrapped)
	if err != nil {
		return nil, err
	}
	return box.OpenWith(sealed, dekAAD(userID))
}
