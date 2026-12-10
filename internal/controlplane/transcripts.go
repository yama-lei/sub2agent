package controlplane

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"

	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/password"
)

// ErrTranscriptKeyStale is a transcript key (KEK) that does not open the
// user's archive key: it was derived from a password since changed.
var ErrTranscriptKeyStale = errors.New("controlplane: transcript key is out of date")

// TranscriptKEK derives the key that wraps userID's transcript archive key
// from their portal password (dev-docs/spec.md §7.2). The caller has
// verified the password. The KEK is never stored.
func (p *SQLiteProvider) TranscriptKEK(ctx context.Context, userID, pw string) ([]byte, error) {
	salt, err := p.transcriptSalt(ctx, userID)
	if err != nil {
		return nil, err
	}
	return password.DeriveKey(pw, salt), nil
}

// transcriptSalt returns userID's KEK salt, creating it on first use.
func (p *SQLiteProvider) transcriptSalt(ctx context.Context, userID string) ([]byte, error) {
	for i := 0; i < 2; i++ {
		var enc string
		err := p.db.QueryRowContext(ctx, `SELECT transcript_salt FROM users WHERE id = ?`, userID).Scan(&enc)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		if err != nil {
			return nil, err
		}
		if enc != "" {
			return base64.StdEncoding.DecodeString(enc)
		}
		salt := make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			return nil, err
		}
		if _, err := p.db.ExecContext(ctx, `UPDATE users SET transcript_salt = ? WHERE id = ? AND transcript_salt = ''`,
			base64.StdEncoding.EncodeToString(salt), userID); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("controlplane: transcript salt not stored")
}

// TranscriptDEK opens userID's archive key with kek, creating the key on
// first use, and returns it with the archive generation it belongs to.
// ErrTranscriptKeyStale: kek is not the current password's.
func (p *SQLiteProvider) TranscriptDEK(ctx context.Context, userID string, kek []byte) ([]byte, int, error) {
	box, err := crypto.NewBox(kek)
	if err != nil {
		return nil, 0, ErrTranscriptKeyStale
	}
	aad := []byte("sub2agent-transcript-dek:" + userID)
	for i := 0; i < 2; i++ {
		var wrapped string
		var gen int
		err := p.db.QueryRowContext(ctx, `SELECT transcript_dek, transcript_gen FROM users WHERE id = ?`, userID).Scan(&wrapped, &gen)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, ErrUserNotFound
		}
		if err != nil {
			return nil, 0, err
		}
		if wrapped != "" {
			raw, err := base64.StdEncoding.DecodeString(wrapped)
			if err != nil {
				return nil, 0, ErrTranscriptKeyStale
			}
			dek, err := box.OpenWith(raw, aad)
			if err != nil {
				return nil, 0, ErrTranscriptKeyStale
			}
			return dek, gen, nil
		}
		dek := make([]byte, crypto.KeySize)
		if _, err := rand.Read(dek); err != nil {
			return nil, 0, err
		}
		sealed, err := box.SealWith(dek, aad)
		if err != nil {
			return nil, 0, err
		}
		// Only the first writer wins; a racing one re-reads and opens it.
		if _, err := p.db.ExecContext(ctx, `UPDATE users SET transcript_dek = ? WHERE id = ? AND transcript_dek = ''`,
			base64.StdEncoding.EncodeToString(sealed), userID); err != nil {
			return nil, 0, err
		}
	}
	return nil, 0, errors.New("controlplane: transcript key not stored")
}

// RewrapTranscriptKey re-wraps userID's archive key for a new password,
// so the archive survives a password change. When the old password does
// not open it, the archive key is reset instead.
func (p *SQLiteProvider) RewrapTranscriptKey(ctx context.Context, userID, oldPw, newPw string) error {
	var wrapped string
	if err := p.db.QueryRowContext(ctx, `SELECT transcript_dek FROM users WHERE id = ?`, userID).Scan(&wrapped); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUserNotFound
		}
		return err
	}
	if wrapped == "" {
		return nil
	}
	salt, err := p.transcriptSalt(ctx, userID)
	if err != nil {
		return err
	}
	dek, _, err := p.TranscriptDEK(ctx, userID, password.DeriveKey(oldPw, salt))
	if err != nil {
		return p.ResetTranscriptKey(ctx, userID)
	}
	box, err := crypto.NewBox(password.DeriveKey(newPw, salt))
	if err != nil {
		return err
	}
	sealed, err := box.SealWith(dek, []byte("sub2agent-transcript-dek:"+userID))
	if err != nil {
		return err
	}
	return p.updateUser(ctx, userID, `transcript_dek = ?`, base64.StdEncoding.EncodeToString(sealed))
}

// ResetTranscriptKey drops userID's archive key, for a password set
// without the old one: the archive can no longer be read and starts over
// under a new generation, refilled from the user's local copies.
func (p *SQLiteProvider) ResetTranscriptKey(ctx context.Context, userID string) error {
	return p.updateUser(ctx, userID, `transcript_dek = '', transcript_gen = transcript_gen + 1`)
}
