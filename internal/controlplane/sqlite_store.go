package controlplane

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/proto"
	_ "modernc.org/sqlite"
)

var (
	ErrUnauthorized  = errors.New("controlplane: unauthorized")
	ErrBudgetReached = errors.New("controlplane: daily budget exceeded")
	ErrAgentDenied   = errors.New("controlplane: agent not allowed for user")
	ErrNoAccount     = errors.New("controlplane: no available account for agent")
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS users (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL UNIQUE,
	status TEXT NOT NULL DEFAULT 'active',
	allowed_agents TEXT NOT NULL DEFAULT '[]',
	daily_budget_usd REAL NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS api_keys (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	key_prefix TEXT NOT NULL,
	key_hash TEXT NOT NULL UNIQUE,
	revoked_at INTEGER,
	last_used_at INTEGER,
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS accounts (
	id TEXT PRIMARY KEY,
	agent TEXT NOT NULL,
	name TEXT NOT NULL UNIQUE,
	status TEXT NOT NULL DEFAULT 'active',
	config_dir TEXT NOT NULL DEFAULT '',
	creds_enc BLOB,
	proxy_url_enc BLOB,
	max_concurrency INTEGER NOT NULL DEFAULT 1,
	priority INTEGER NOT NULL DEFAULT 100,
	cooldown_until INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS usage_logs (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	user_id TEXT NOT NULL,
	account_id TEXT NOT NULL,
	agent TEXT NOT NULL,
	model TEXT NOT NULL,
	input_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cache_read INTEGER NOT NULL DEFAULT 0,
	cache_create INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_usage_user_created ON usage_logs(user_id, created_at);

CREATE TABLE IF NOT EXISTS account_quota (
	account_id TEXT PRIMARY KEY,
	windows TEXT NOT NULL DEFAULT '[]',
	read_at INTEGER NOT NULL DEFAULT 0,
	tried_at INTEGER NOT NULL DEFAULT 0,
	error TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS quota_history (
	account_id TEXT NOT NULL,
	read_at INTEGER NOT NULL,
	windows TEXT NOT NULL,
	PRIMARY KEY (account_id, read_at)
) WITHOUT ROWID;
`

// UserSummary is a safe read view of a user (never contains raw keys).
type UserSummary struct {
	ID             string
	Name           string
	Role           string
	Status         string
	AllowedAgents  []string
	DailyBudgetUSD float64
	Email          string // "" until set; the portal sign-in name
	HasPassword    bool   // may sign in to the portal
	// MustChangePassword: the password is a one-time one (generated, or
	// set by an admin); the user sets their own before doing anything else.
	MustChangePassword bool
	CreatedAt          time.Time
}

// AccountSummary is a safe read view of an upstream account (never exposes secrets).
type AccountSummary struct {
	ID             string
	Agent          string
	Name           string
	Status         string
	ConfigDir      string
	HasProxy       bool
	MaxConcurrency int
	Priority       int
	CooldownUntil  time.Time
	LastError      string
	Method         string // account sign-in method
	Email          string
	Plan           string
	HasCredentials bool
	RenewedAt      time.Time
	ActiveLeases   int
}

type activeLease struct {
	leaseID   string
	userID    string
	accountID string
	agent     string
	expiresAt time.Time
}

// SQLiteProvider is the built-in self-contained ControlPlane backed by SQLite WAL.
type SQLiteProvider struct {
	credMu sync.Mutex // serialises credential read-merge-write
	db     *sql.DB
	box    *crypto.Box

	mu            sync.Mutex
	activeByLease map[string]*activeLease
	activeCount   map[string]int         // accountID -> concurrent active leases
	renewing      map[string]*sync.Mutex // accountID -> held while its sign-in is renewed
	sticky        map[string]string      // stickySession -> accountID
	cooldownDur   time.Duration
	leaseTTL      time.Duration
}

// OpenSQLite opens (and migrates) the encrypted SQLite ControlPlane store.
func OpenSQLite(dsn string, box *crypto.Box) (*SQLiteProvider, error) {
	if box == nil {
		return nil, errors.New("controlplane: encryption box is required")
	}
	if dsn != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dsn), 0o700); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // serialize SQLite writes cleanly
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA busy_timeout=5000",
		"PRAGMA foreign_keys=ON",
		"PRAGMA secure_delete=ON", // a dropped key does not linger in the file
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("%s: %w", pragma, err)
		}
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if err := migrateColumns(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if _, err := db.Exec(workspaceSchemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if _, err := db.Exec(reportsSchemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if _, err := db.Exec(mcpSchemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS users_email ON users(email) WHERE email != ''`); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if dsn != ":memory:" {
		_ = os.Chmod(dsn, 0o600)
	}
	return &SQLiteProvider{
		db:            db,
		box:           box,
		activeByLease: map[string]*activeLease{},
		activeCount:   map[string]int{},
		sticky:        map[string]string{},
		renewing:      map[string]*sync.Mutex{},
		cooldownDur:   5 * time.Minute,
		leaseTTL:      15 * time.Minute,
	}, nil
}

// Close closes the underlying SQLite handle.
func (p *SQLiteProvider) Close() error { return p.db.Close() }

// CreateUser creates a new user and issues its first API key (returned ONCE in plaintext).
func (p *SQLiteProvider) CreateUser(ctx context.Context, name string, allowedAgents []string, dailyBudgetUSD float64) (userID, rawAPIKey string, err error) {
	uid, err := p.NewUser(ctx, NewUserParams{Name: name, AllowedAgents: allowedAgents, DailyBudgetUSD: dailyBudgetUSD})
	if err != nil {
		return "", "", err
	}
	rawKey, err := p.CreateAPIKey(ctx, uid)
	if err != nil {
		return "", "", err
	}
	return uid, rawKey, nil
}

// CreateAPIKey mints a new API key for userID and returns it. See CreateKey.
func (p *SQLiteProvider) CreateAPIKey(ctx context.Context, userID string) (string, error) {
	_, raw, err := p.CreateKey(ctx, userID, "")
	return raw, err
}

// ListUsers returns safe user metadata.
func (p *SQLiteProvider) ListUsers(ctx context.Context) ([]UserSummary, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT id, name, role, status, allowed_agents, daily_budget_usd, email, password_hash != '', must_change_password != 0, created_at FROM users ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserSummary
	for rows.Next() {
		var u UserSummary
		var agentsRaw string
		var created int64
		if err := rows.Scan(&u.ID, &u.Name, &u.Role, &u.Status, &agentsRaw, &u.DailyBudgetUSD, &u.Email, &u.HasPassword, &u.MustChangePassword, &created); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(agentsRaw), &u.AllowedAgents)
		u.CreatedAt = time.Unix(created, 0)
		out = append(out, u)
	}
	return out, rows.Err()
}

// AddAccountParams specifies an upstream account to encrypt and store.
type AddAccountParams struct {
	Agent          string
	Name           string
	ConfigDir      string
	Credentials    map[string][]byte
	ProxyURL       string
	MaxConcurrency int
	Priority       int
}

// AddAccount encrypts credentials/proxy URL at rest and inserts the account.
func (p *SQLiteProvider) AddAccount(ctx context.Context, in AddAccountParams) (string, error) {
	id, err := crypto.RandomHex(8)
	if err != nil {
		return "", err
	}
	if in.MaxConcurrency <= 0 {
		in.MaxConcurrency = 1
	}
	if in.Priority == 0 {
		in.Priority = 100
	}
	var credsEnc []byte
	if len(in.Credentials) > 0 {
		b, err := json.Marshal(in.Credentials)
		if err != nil {
			return "", err
		}
		if credsEnc, err = p.box.Seal(b); err != nil {
			return "", err
		}
	}
	var proxyEnc []byte
	if in.ProxyURL != "" {
		if proxyEnc, err = p.box.Seal([]byte(in.ProxyURL)); err != nil {
			return "", err
		}
	}
	if _, err := p.db.ExecContext(ctx,
		`INSERT INTO accounts(id, agent, name, status, config_dir, creds_enc, proxy_url_enc, max_concurrency, priority, updated_at)
		 VALUES(?, ?, ?, 'active', ?, ?, ?, ?, ?, ?)`,
		id, in.Agent, in.Name, in.ConfigDir, credsEnc, proxyEnc, in.MaxConcurrency, in.Priority, time.Now().Unix(),
	); err != nil {
		return "", err
	}
	return id, nil
}

// SetAccountStatus enables or disables an account by ID or name.
func (p *SQLiteProvider) SetAccountStatus(ctx context.Context, idOrName, status string) error {
	res, err := p.db.ExecContext(ctx, `UPDATE accounts SET status = ?, updated_at = ? WHERE id = ? OR name = ?`,
		status, time.Now().Unix(), idOrName, idOrName)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("account %q not found", idOrName)
	}
	return nil
}

// ListAccounts returns safe account summaries (no decrypted credentials or proxy passwords).
func (p *SQLiteProvider) ListAccounts(ctx context.Context) ([]AccountSummary, error) {
	rows, err := p.db.QueryContext(ctx,
		`SELECT id, agent, name, status, config_dir, LENGTH(COALESCE(proxy_url_enc, X'')) > 0,
		        max_concurrency, priority, cooldown_until, last_error, method, email, plan,
		        LENGTH(COALESCE(creds_enc, X'')) + LENGTH(COALESCE(env_enc, X'')) > 0, renewed_at
		 FROM accounts ORDER BY agent, priority DESC, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountSummary
	for rows.Next() {
		var a AccountSummary
		var cd, renewed int64
		if err := rows.Scan(&a.ID, &a.Agent, &a.Name, &a.Status, &a.ConfigDir, &a.HasProxy,
			&a.MaxConcurrency, &a.Priority, &cd, &a.LastError, &a.Method, &a.Email, &a.Plan,
			&a.HasCredentials, &renewed); err != nil {
			return nil, err
		}
		if cd > 0 {
			a.CooldownUntil = time.Unix(cd, 0)
		}
		if renewed > 0 {
			a.RenewedAt = time.Unix(renewed, 0)
		}
		p.mu.Lock()
		a.ActiveLeases = p.activeCount[a.ID]
		p.mu.Unlock()
		out = append(out, a)
	}
	return out, rows.Err()
}

// Authenticate validates a bearer API key against SHA-256 hashes in api_keys.
func (p *SQLiteProvider) Authenticate(ctx context.Context, bearerToken string) (*Principal, error) {
	if bearerToken == "" {
		return nil, ErrUnauthorized
	}
	hash := crypto.HashAPIKey(bearerToken)
	var keyID, userID, userStatus, agentsRaw, role string
	var dailyBudget float64
	var synced bool
	err := p.db.QueryRowContext(ctx, `
		SELECT k.id, u.id, u.status, u.allowed_agents, u.daily_budget_usd, u.role, k.transcript_dek != ''
		FROM api_keys k
		JOIN users u ON u.id = k.user_id
		WHERE k.key_hash = ? AND k.revoked_at IS NULL
	`, hash).Scan(&keyID, &userID, &userStatus, &agentsRaw, &dailyBudget, &role, &synced)
	if err != nil || userStatus != "active" {
		return nil, ErrUnauthorized
	}
	_, _ = p.db.ExecContext(ctx, `UPDATE api_keys SET last_used_at = ? WHERE id = ?`, time.Now().Unix(), keyID)

	var agents []string
	_ = json.Unmarshal([]byte(agentsRaw), &agents)
	return &Principal{
		UserID:        userID,
		KeyID:         keyID,
		AllowedAgents: agents,
		DailyBudget:   dailyBudget,
		Admin:         role == "admin",
		Sync:          synced,
	}, nil
}

func (p *SQLiteProvider) checkBudget(ctx context.Context, principal *Principal) error {
	if principal == nil || principal.DailyBudget <= 0 {
		return nil
	}
	reached, err := p.spent(ctx, principal.UserID, principal.DailyBudget)
	if err == nil && reached {
		err = ErrBudgetReached
	}
	return err
}

func (p *SQLiteProvider) spent(ctx context.Context, userID string, budget float64) (bool, error) {
	if budget <= 0 {
		return false, nil
	}
	spent, err := p.SpentSince(ctx, userID, DayStart(time.Now()))
	return spent >= budget, err
}

// BudgetReached reads the budget afresh, so an admin's change counts for
// sessions that already run.
func (p *SQLiteProvider) BudgetReached(ctx context.Context, userID string) (bool, error) {
	var budget float64
	if err := p.db.QueryRowContext(ctx, `SELECT daily_budget_usd FROM users WHERE id = ?`, userID).Scan(&budget); err != nil {
		return false, err
	}
	return p.spent(ctx, userID, budget)
}

type accountRow struct {
	method         string
	id             string
	agent          string
	configDir      string
	credsEnc       []byte
	envEnc         []byte
	proxyEnc       []byte
	maxConcurrency int
	priority       int
	// Only AcquireLease fills these.
	quotaLeft float64 // percent, see quotaLeft
	spent     bool    // the last reading shows an account-wide window used up
}

// AcquireLease selects a healthy, non-cooled-down account with free concurrency
// (the session's own account first, then in rankLocked's order), decrypts its
// credentials, and returns a lease.
func (p *SQLiteProvider) AcquireLease(ctx context.Context, req LeaseRequest) (*AccountLease, error) {
	if req.Principal != nil {
		if len(req.Principal.AllowedAgents) > 0 && !slices.Contains(req.Principal.AllowedAgents, req.Agent) {
			return nil, ErrAgentDenied
		}
		if err := p.checkBudget(ctx, req.Principal); err != nil {
			return nil, err
		}
	}

	now := time.Now()
	rows, err := p.db.QueryContext(ctx, `
		SELECT a.id, a.agent, a.method, a.config_dir, a.creds_enc, a.env_enc, a.proxy_url_enc, a.max_concurrency, a.priority,
		       COALESCE(q.windows, '[]'), COALESCE(q.read_at, 0)
		FROM accounts a LEFT JOIN account_quota q ON q.account_id = a.id
		WHERE a.agent = ? AND a.status = 'active' AND a.cooldown_until <= ?
	`, req.Agent, now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var candidates []accountRow
	for rows.Next() {
		var r accountRow
		var quota string
		var readAt int64
		if err := rows.Scan(&r.id, &r.agent, &r.method, &r.configDir, &r.credsEnc, &r.envEnc, &r.proxyEnc, &r.maxConcurrency, &r.priority, &quota, &readAt); err != nil {
			return nil, err
		}
		if slices.Contains(req.ExcludeIDs, r.id) {
			continue
		}
		var windows []proto.QuotaWindow
		if err := json.Unmarshal([]byte(quota), &windows); err != nil {
			// The reading only orders accounts: a bad one is no reading.
			log.Printf("sub2agentd: quota reading of account %s: %v", r.id, err)
			windows = nil
		}
		r.quotaLeft = quotaLeft(windows, readAt, now)
		r.spent = !exhaustedUntil(windows, now).IsZero()
		candidates = append(candidates, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	p.mu.Lock()
	p.reapExpiredLocked(now)
	p.rankLocked(candidates)
	var chosen *accountRow
	if req.StickySession != "" {
		if stickyID, ok := p.sticky[req.StickySession]; ok {
			for i := range candidates {
				c := &candidates[i]
				if c.id == stickyID && p.activeCount[c.id] < c.maxConcurrency {
					chosen = c
					break
				}
			}
		}
	}
	if chosen == nil {
		for i := range candidates {
			c := &candidates[i]
			if p.activeCount[c.id] < c.maxConcurrency {
				chosen = c
				break
			}
		}
	}
	if chosen == nil {
		p.mu.Unlock()
		return nil, ErrNoAccount
	}

	leaseID, err := crypto.RandomHex(12)
	if err != nil {
		p.mu.Unlock()
		return nil, err
	}
	exp := now.Add(p.leaseTTL)
	uid := ""
	if req.Principal != nil {
		uid = req.Principal.UserID
	}
	p.activeByLease[leaseID] = &activeLease{
		leaseID:   leaseID,
		userID:    uid,
		accountID: chosen.id,
		agent:     chosen.agent,
		expiresAt: exp,
	}
	p.activeCount[chosen.id]++
	if req.StickySession != "" {
		p.sticky[req.StickySession] = chosen.id
	}
	p.mu.Unlock()

	var creds map[string][]byte
	if len(chosen.credsEnc) > 0 {
		plain, err := p.box.Open(chosen.credsEnc)
		if err != nil {
			_ = p.ReleaseLease(ctx, leaseID, ReleaseError)
			return nil, fmt.Errorf("decrypt credentials: %w", err)
		}
		if err := json.Unmarshal(plain, &creds); err != nil {
			_ = p.ReleaseLease(ctx, leaseID, ReleaseError)
			return nil, err
		}
	}
	var env map[string]string
	if len(chosen.envEnc) > 0 {
		plain, err := p.box.Open(chosen.envEnc)
		if err == nil {
			err = json.Unmarshal(plain, &env)
		}
		if err != nil {
			_ = p.ReleaseLease(ctx, leaseID, ReleaseError)
			return nil, fmt.Errorf("decrypt env: %w", err)
		}
	}
	var proxyURL string
	if len(chosen.proxyEnc) > 0 {
		plain, err := p.box.Open(chosen.proxyEnc)
		if err != nil {
			_ = p.ReleaseLease(ctx, leaseID, ReleaseError)
			return nil, fmt.Errorf("decrypt proxy_url: %w", err)
		}
		proxyURL = string(plain)
	}
	dev, err := p.accountDevice(ctx, chosen.id)
	if err != nil {
		_ = p.ReleaseLease(ctx, leaseID, ReleaseError)
		return nil, err
	}

	return &AccountLease{
		LeaseID:     leaseID,
		AccountID:   chosen.id,
		Agent:       chosen.agent,
		Method:      chosen.method,
		ConfigDir:   chosen.configDir,
		Credentials: creds,
		Env:         env,
		ProxyURL:    proxyURL,
		Device:      dev,
		ExpiresAt:   exp,
	}, nil
}

func (p *SQLiteProvider) reapExpiredLocked(now time.Time) {
	for id, l := range p.activeByLease {
		if now.After(l.expiresAt) {
			delete(p.activeByLease, id)
			if p.activeCount[l.accountID] > 0 {
				p.activeCount[l.accountID]--
			}
		}
	}
}

// Heartbeat extends the lease TTL.
func (p *SQLiteProvider) Heartbeat(ctx context.Context, leaseID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	l, ok := p.activeByLease[leaseID]
	if !ok {
		return errors.New("controlplane: lease not found")
	}
	l.expiresAt = time.Now().Add(p.leaseTTL)
	return nil
}

// StoreCredentials merges refreshed credential files into the account's
// encrypted set in one transaction; files not named are kept.
func (p *SQLiteProvider) StoreCredentials(ctx context.Context, accountID string, files map[string][]byte) error {
	if len(files) == 0 {
		return nil
	}
	p.credMu.Lock()
	defer p.credMu.Unlock()
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var enc []byte
	if err := tx.QueryRowContext(ctx, `SELECT creds_enc FROM accounts WHERE id = ?`, accountID).Scan(&enc); err != nil {
		return fmt.Errorf("controlplane: account %s: %w", accountID, err)
	}
	creds := map[string][]byte{}
	if len(enc) > 0 {
		plain, err := p.box.Open(enc)
		if err != nil {
			return fmt.Errorf("decrypt credentials: %w", err)
		}
		if err := json.Unmarshal(plain, &creds); err != nil {
			return err
		}
	}
	for rel, b := range files {
		creds[rel] = b
	}
	b, err := json.Marshal(creds)
	if err != nil {
		return err
	}
	if enc, err = p.box.Seal(b); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE accounts SET creds_enc = ?, updated_at = ? WHERE id = ?`,
		enc, time.Now().Unix(), accountID); err != nil {
		return err
	}
	return tx.Commit()
}

// ReportUsage appends a usage record for accounting and daily budget checks.
func (p *SQLiteProvider) ReportUsage(ctx context.Context, leaseID string, report UsageReport) error {
	p.mu.Lock()
	l := p.activeByLease[leaseID]
	p.mu.Unlock()
	uid, aid := report.UserID, report.AccountID
	if l != nil {
		uid, aid = cmp.Or(uid, l.userID), cmp.Or(aid, l.accountID)
	}
	id, err := crypto.RandomHex(8)
	if err != nil {
		return err
	}
	turns := 1
	if report.Continued {
		turns = 0
	}
	_, err = p.db.ExecContext(ctx, `
		INSERT INTO usage_logs(id, session_id, user_id, account_id, agent, model, input_tokens, output_tokens, cache_read, cache_create, cost_usd, turns, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, report.SessionID, uid, aid, report.Agent, report.Model,
		report.InputTokens, report.OutputTokens, report.CacheRead, report.CacheCreate, report.CostUSD, turns, time.Now().Unix())
	return err
}

// ReleaseLease frees the concurrency slot and applies cooldowns on rate-limit/auth failures.
func (p *SQLiteProvider) ReleaseLease(ctx context.Context, leaseID string, reason ReleaseReason) error {
	p.mu.Lock()
	l, ok := p.activeByLease[leaseID]
	if ok {
		delete(p.activeByLease, leaseID)
		if p.activeCount[l.accountID] > 0 {
			p.activeCount[l.accountID]--
		}
	}
	p.mu.Unlock()
	if !ok {
		return nil
	}
	if reason == ReleaseRateLimited {
		return p.CoolDown(ctx, l.accountID, time.Time{})
	}
	if reason == ReleaseAuthFailed {
		_, err := p.db.ExecContext(ctx,
			`UPDATE accounts SET status = 'disabled', last_error = ?, updated_at = ? WHERE id = ?`,
			string(reason), time.Now().Unix(), l.accountID)
		return err
	}
	return nil
}

// SetLeaseTTL changes how long a lease lives without a heartbeat. Sessions
// heartbeat at a third of it.
func (p *SQLiteProvider) SetLeaseTTL(d time.Duration) {
	p.mu.Lock()
	p.leaseTTL = d
	p.mu.Unlock()
}
