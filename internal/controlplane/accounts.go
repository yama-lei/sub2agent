package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/yama-lei/sub2agent/internal/crypto"
)

// ErrAccountNotFound is an account id or name the store does not have.
var ErrAccountNotFound = errors.New("controlplane: account not found")

const (
	MethodCodexAPIKey  = "codex-apikey"
	MethodClaudeAPIKey = "claude-apikey"
)

func IsAPIKeyMethod(method string) bool {
	return method == MethodCodexAPIKey || method == MethodClaudeAPIKey
}

// columns added after the first schema; each is added when missing.
var addedColumns = []struct{ table, name, decl string }{
	{"usage_logs", "turns", "INTEGER NOT NULL DEFAULT 1"},
	{"accounts", "env_enc", "BLOB"},
	{"accounts", "identity", "TEXT NOT NULL DEFAULT ''"},
	{"accounts", "method", "TEXT NOT NULL DEFAULT ''"},
	{"accounts", "email", "TEXT NOT NULL DEFAULT ''"},
	{"accounts", "plan", "TEXT NOT NULL DEFAULT ''"},
	{"accounts", "renewed_at", "INTEGER NOT NULL DEFAULT 0"},
	{"accounts", "device", "TEXT NOT NULL DEFAULT ''"},
	{"users", "role", "TEXT NOT NULL DEFAULT 'user'"},
	{"api_keys", "name", "TEXT NOT NULL DEFAULT ''"},
	{"api_keys", "key_enc", "BLOB"},
	{"api_keys", "transcript_dek", "TEXT NOT NULL DEFAULT ''"},
	{"users", "email", "TEXT NOT NULL DEFAULT ''"},
	{"users", "password_hash", "TEXT NOT NULL DEFAULT ''"},
	{"users", "must_change_password", "INTEGER NOT NULL DEFAULT 0"},
	{"users", "transcript_salt", "TEXT NOT NULL DEFAULT ''"},
	{"users", "transcript_dek", "TEXT NOT NULL DEFAULT ''"},
	{"users", "transcript_gen", "INTEGER NOT NULL DEFAULT 0"},
}

func migrateColumns(db *sql.DB) error {
	for _, c := range addedColumns {
		rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, c.table)
		if err != nil {
			return err
		}
		have := false
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				rows.Close()
				return err
			}
			have = have || n == c.name
		}
		rows.Close()
		if have {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.name + ` ` + c.decl); err != nil {
			return fmt.Errorf("add %s.%s: %w", c.table, c.name, err)
		}
	}
	_, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_accounts_identity ON accounts(agent, identity) WHERE identity != ''`)
	return err
}

// SignedIn is an account a sign-in produced: its credential files (paths
// relative to the sandbox home), the env it runs with, and who it is.
type SignedIn struct {
	Agent string
	// Identity is the vendor's own unique id of the account (ChatGPT
	// account id, Google email, Claude account uuid, a setup-token's
	// hash): a second sign-in to the same account replaces its sign-in
	// instead of adding another account.
	Identity    string
	Email       string
	Plan        string
	Method      string
	Credentials map[string][]byte
	Env         map[string]string
}

// SaveSignInParams is where and how a sign-in is kept.
type SaveSignInParams struct {
	SignedIn
	Name           string // "" = the email, or the agent and a short id
	ProxyURL       string // kept for a new account; an existing one keeps its own unless set
	MaxConcurrency int
	Priority       int
	ReplaceID      string // replace the key on this account, preserving its pool settings
}

// SaveSignIn keeps a sign-in: the account with the same agent and
// identity gets the new credentials in place of its old ones (and is
// active again); otherwise a new account is added. It answers the
// account's id and whether it existed.
func (p *SQLiteProvider) SaveSignIn(ctx context.Context, in SaveSignInParams) (id string, existed bool, err error) {
	if in.Agent == "" || in.Identity == "" {
		return "", false, errors.New("controlplane: a sign-in needs an agent and an identity")
	}
	if in.ReplaceID != "" && !IsAPIKeyMethod(in.Method) {
		return "", false, errors.New("controlplane: replacement requires an API key sign-in method")
	}
	if len(in.Credentials) == 0 && len(in.Env) == 0 {
		return "", false, errors.New("controlplane: a sign-in carried no credential")
	}
	credsEnc, err := p.sealJSON(in.Credentials)
	if err != nil {
		return "", false, err
	}
	var proxyEnc []byte
	if in.ProxyURL != "" {
		if proxyEnc, err = p.box.Seal([]byte(in.ProxyURL)); err != nil {
			return "", false, err
		}
	}
	now := time.Now().Unix()

	p.credMu.Lock()
	defer p.credMu.Unlock()
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `SELECT id FROM accounts WHERE agent = ? AND identity = ?`, in.Agent, in.Identity).Scan(&id)
	if in.ReplaceID != "" {
		if err == nil && id != in.ReplaceID {
			return "", false, errors.New("the API key already belongs to another account")
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
		// A new key on an existing account keeps the account's endpoint:
		// the key is what is being rotated, and dropping a relay's address
		// would quietly send the next key to the vendor instead.
		old, envErr := p.envOf(ctx, tx, in.ReplaceID)
		if envErr != nil {
			return "", false, envErr
		}
		for _, k := range EndpointEnvKeys {
			if _, ok := in.Env[k]; ok {
				continue
			}
			if v := old[k]; v != "" {
				if in.Env == nil {
					in.Env = map[string]string{}
				}
				in.Env[k] = v
			}
		}
	}
	envEnc, sealErr := p.sealJSON(in.Env)
	if sealErr != nil {
		return "", false, sealErr
	}
	if in.ReplaceID != "" {
		res, err := tx.ExecContext(ctx, `UPDATE accounts SET identity = ?, creds_enc = ?, env_enc = ?,
			last_error = '', cooldown_until = 0, renewed_at = ?, updated_at = ? WHERE id = ? AND agent = ? AND method = ?`,
			in.Identity, credsEnc, envEnc, now, now, in.ReplaceID, in.Agent, in.Method)
		if err != nil {
			return "", false, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return "", false, err
		} else if n == 0 {
			return "", false, errors.New("no account matches the requested agent and API key method")
		}
		return in.ReplaceID, true, tx.Commit()
	}
	switch {
	case err == nil:
		existed = true
		q := `UPDATE accounts SET creds_enc = ?, env_enc = ?, method = ?, email = ?, plan = ?, status = 'active',
			last_error = '', cooldown_until = 0, renewed_at = ?, updated_at = ?`
		args := []any{credsEnc, envEnc, in.Method, in.Email, in.Plan, now, now}
		if proxyEnc != nil {
			q += `, proxy_url_enc = ?`
			args = append(args, proxyEnc)
		}
		args = append(args, id)
		if _, err := tx.ExecContext(ctx, q+` WHERE id = ?`, args...); err != nil {
			return "", false, err
		}
	case errors.Is(err, sql.ErrNoRows):
		if id, err = crypto.RandomHex(8); err != nil {
			return "", false, err
		}
		name, err := freeName(ctx, tx, accountName(in), id)
		if err != nil {
			return "", false, err
		}
		if in.MaxConcurrency <= 0 {
			in.MaxConcurrency = 1
		}
		if in.Priority == 0 {
			in.Priority = 100
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO accounts(id, agent, name, status, config_dir, creds_enc, env_enc, proxy_url_enc,
			   max_concurrency, priority, identity, method, email, plan, renewed_at, updated_at)
			 VALUES(?, ?, ?, 'active', '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, in.Agent, name, credsEnc, envEnc, proxyEnc, in.MaxConcurrency, in.Priority,
			in.Identity, in.Method, in.Email, in.Plan, now, now); err != nil {
			return "", false, err
		}
	default:
		return "", false, err
	}
	return id, existed, tx.Commit()
}

// envOf reads an account's stored environment, so a replacement can keep
// what the old sign-in set.
func (p *SQLiteProvider) envOf(ctx context.Context, tx *sql.Tx, id string) (map[string]string, error) {
	var enc []byte
	err := tx.QueryRowContext(ctx, `SELECT env_enc FROM accounts WHERE id = ?`, id).Scan(&enc)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return map[string]string{}, nil
	case err != nil:
		return nil, err
	case len(enc) == 0:
		return map[string]string{}, nil
	}
	raw, err := p.box.Open(enc)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func accountName(in SaveSignInParams) string {
	if n := strings.TrimSpace(in.Name); n != "" {
		return n
	}
	if in.Email != "" {
		return in.Agent + ":" + in.Email
	}
	short := in.Identity
	if i := strings.LastIndexByte(short, ':'); i >= 0 {
		short = short[i+1:]
	}
	if len(short) > 8 {
		short = short[:8]
	}
	return in.Agent + ":" + short
}

// freeName is name, or name with the account id's start after it when
// another account has it (names are unique).
func freeName(ctx context.Context, tx *sql.Tx, name, id string) (string, error) {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts WHERE name = ?`, name).Scan(&n); err != nil {
		return "", err
	}
	if n == 0 {
		return name, nil
	}
	return name + "#" + id[:6], nil
}

func (p *SQLiteProvider) sealJSON(v any) ([]byte, error) {
	switch m := v.(type) {
	case map[string][]byte:
		if len(m) == 0 {
			return nil, nil
		}
	case map[string]string:
		if len(m) == 0 {
			return nil, nil
		}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return p.box.Seal(b)
}

// StoredSignIn is an account's sign-in as the store holds it, decrypted.
type StoredSignIn struct {
	ID          string
	Agent       string
	Status      string
	ProxyURL    string
	Credentials map[string][]byte
	Env         map[string]string
	RenewedAt   time.Time
}

// SignInOf reads an account's sign-in.
func (p *SQLiteProvider) SignInOf(ctx context.Context, accountID string) (StoredSignIn, error) {
	var s StoredSignIn
	var credsEnc, envEnc, proxyEnc []byte
	var renewed int64
	err := p.db.QueryRowContext(ctx,
		`SELECT id, agent, status, creds_enc, env_enc, proxy_url_enc, renewed_at FROM accounts WHERE id = ?`,
		accountID).Scan(&s.ID, &s.Agent, &s.Status, &credsEnc, &envEnc, &proxyEnc, &renewed)
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrAccountNotFound
	}
	if err != nil {
		return s, err
	}
	if renewed > 0 {
		s.RenewedAt = time.Unix(renewed, 0)
	}
	if err := p.openJSON(credsEnc, &s.Credentials); err != nil {
		return s, fmt.Errorf("decrypt credentials: %w", err)
	}
	if err := p.openJSON(envEnc, &s.Env); err != nil {
		return s, fmt.Errorf("decrypt env: %w", err)
	}
	if len(proxyEnc) > 0 {
		b, err := p.box.Open(proxyEnc)
		if err != nil {
			return s, fmt.Errorf("decrypt proxy_url: %w", err)
		}
		s.ProxyURL = string(b)
	}
	return s, nil
}

func (p *SQLiteProvider) openJSON(enc []byte, v any) error {
	if len(enc) == 0 {
		return nil
	}
	b, err := p.box.Open(enc)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// RenewFunc renews a sign-in. It answers the credential files that
// changed (nil for none), or an error. A refused error (Refused) means the
// vendor no longer takes the sign-in.
type RenewFunc func(ctx context.Context, s StoredSignIn) (changed map[string][]byte, err error)

// Refused marks a renewal the vendor turned away: the account must be
// signed in to again.
type Refused struct{ Msg string }

func (e *Refused) Error() string { return e.Msg }

// RenewSignIn runs renew on the account's stored sign-in while holding the
// account's renewal lock, keeps what it changed, and answers the account's
// credentials as they now are. Two renewals of one account never run at
// once, so a refresh token that rotates is spent once; the second renewal
// reads what the first stored. A Refused renewal disables the account with
// the reason as its last error. renewed_at moves only when renew changed
// something: a renewal that found nothing due doesn't count as one.
func (p *SQLiteProvider) RenewSignIn(ctx context.Context, accountID string, renew RenewFunc) (map[string][]byte, error) {
	p.mu.Lock()
	m := p.renewing[accountID]
	if m == nil {
		m = &sync.Mutex{}
		p.renewing[accountID] = m
	}
	p.mu.Unlock()
	m.Lock()
	defer m.Unlock()

	s, err := p.SignInOf(ctx, accountID)
	if err != nil {
		return nil, err
	}
	changed, err := renew(ctx, s)
	var refused *Refused
	if errors.As(err, &refused) {
		_, _ = p.db.ExecContext(ctx, `UPDATE accounts SET status = 'disabled', last_error = ?, updated_at = ? WHERE id = ?`,
			"signed out: "+refused.Msg, time.Now().Unix(), accountID)
		return nil, err
	}
	if err != nil {
		_, _ = p.db.ExecContext(ctx, `UPDATE accounts SET last_error = ?, updated_at = ? WHERE id = ?`,
			"renewal: "+err.Error(), time.Now().Unix(), accountID)
		return nil, err
	}
	if len(changed) == 0 {
		return s.Credentials, nil
	}
	if err := p.StoreCredentials(ctx, accountID, changed); err != nil {
		return nil, err
	}
	if _, err := p.db.ExecContext(ctx, `UPDATE accounts SET renewed_at = ?, last_error = '' WHERE id = ?`, time.Now().Unix(), accountID); err != nil {
		return nil, err
	}
	if s.Credentials == nil {
		s.Credentials = map[string][]byte{}
	}
	for k, v := range changed {
		s.Credentials[k] = v
	}
	return s.Credentials, nil
}

// UpdateAccountParams changes an account's settings; nil leaves one as it is.
type UpdateAccountParams struct {
	Name           *string
	ProxyURL       *string // "" removes the proxy
	MaxConcurrency *int
	Priority       *int
	Status         *string // active | disabled
}

// UpdateAccount changes an account's settings.
func (p *SQLiteProvider) UpdateAccount(ctx context.Context, id string, in UpdateAccountParams) error {
	sets, args := []string{}, []any{}
	if in.Name != nil {
		n := strings.TrimSpace(*in.Name)
		if n == "" {
			return errors.New("controlplane: an account needs a name")
		}
		sets, args = append(sets, "name = ?"), append(args, n)
	}
	if in.ProxyURL != nil {
		var enc []byte
		if *in.ProxyURL != "" {
			var err error
			if enc, err = p.box.Seal([]byte(*in.ProxyURL)); err != nil {
				return err
			}
		}
		sets, args = append(sets, "proxy_url_enc = ?"), append(args, enc)
	}
	if in.MaxConcurrency != nil {
		if *in.MaxConcurrency < 1 {
			return errors.New("controlplane: concurrency must be at least 1")
		}
		sets, args = append(sets, "max_concurrency = ?"), append(args, *in.MaxConcurrency)
	}
	if in.Priority != nil {
		sets, args = append(sets, "priority = ?"), append(args, *in.Priority)
	}
	if in.Status != nil {
		if *in.Status != "active" && *in.Status != "disabled" {
			return fmt.Errorf("controlplane: unknown status %q", *in.Status)
		}
		sets, args = append(sets, "status = ?"), append(args, *in.Status)
		if *in.Status == "active" {
			sets = append(sets, "cooldown_until = 0", "last_error = ''")
		}
	}
	if len(sets) == 0 {
		return nil
	}
	sets, args = append(sets, "updated_at = ?"), append(args, time.Now().Unix(), id)
	res, err := p.db.ExecContext(ctx, `UPDATE accounts SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrAccountNotFound
	}
	return nil
}

// DeleteAccount removes an account and its stored sign-in. Leases it holds
// run to their end.
func (p *SQLiteProvider) DeleteAccount(ctx context.Context, id string) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM accounts WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrAccountNotFound
	}
	// Its quota readings go with it; usage rows stay, they are the books.
	for _, table := range []string{"account_quota", "quota_history"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE account_id = ?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AccountsToRenew lists the active accounts of agents whose sign-in the
// server renews, oldest renewal first.
func (p *SQLiteProvider) AccountsToRenew(ctx context.Context, agents []string, before time.Time) ([]string, error) {
	if len(agents) == 0 {
		return nil, nil
	}
	q := `SELECT id FROM accounts WHERE status = 'active' AND LENGTH(COALESCE(creds_enc, X'')) > 0
		AND method NOT IN (?, ?) AND renewed_at < ? AND agent IN (?` + strings.Repeat(",?", len(agents)-1) + `) ORDER BY renewed_at`
	args := []any{MethodCodexAPIKey, MethodClaudeAPIKey, before.Unix()}
	for _, a := range agents {
		args = append(args, a)
	}
	rows, err := p.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// SetUserRole makes a user an admin ("admin") or not ("user").
func (p *SQLiteProvider) SetUserRole(ctx context.Context, idOrName, role string) error {
	if role != "admin" && role != "user" {
		return fmt.Errorf("controlplane: unknown role %q", role)
	}
	res, err := p.db.ExecContext(ctx, `UPDATE users SET role = ? WHERE id = ? OR name = ?`, role, idOrName, idOrName)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("user %q not found", idOrName)
	}
	return nil
}
