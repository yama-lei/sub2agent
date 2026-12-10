package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// ErrAccountBusy is a quota read of an account whose every slot a session
// holds.
var ErrAccountBusy = errors.New("controlplane: account is busy")

// AccountQuota is an active account's last quota reading.
type AccountQuota struct {
	AccountID string
	Name      string
	Agent     string
	ReadAt    int64 // last good reading; 0 never
	TriedAt   int64
	Error     string
	Windows   []proto.QuotaWindow
}

// SaveQuota records a quota read of an account at at. A failed read
// (readErr set) keeps the last good windows and says why it failed.
func (p *SQLiteProvider) SaveQuota(ctx context.Context, accountID string, windows []proto.QuotaWindow, readErr string, at time.Time) error {
	if readErr != "" {
		_, err := p.db.ExecContext(ctx, `
			INSERT INTO account_quota(account_id, tried_at, error) VALUES(?, ?, ?)
			ON CONFLICT(account_id) DO UPDATE SET tried_at = excluded.tried_at, error = excluded.error
		`, accountID, at.Unix(), readErr)
		return err
	}
	if windows == nil {
		windows = []proto.QuotaWindow{}
	}
	b, err := json.Marshal(windows)
	if err != nil {
		return err
	}
	_, err = p.db.ExecContext(ctx, `
		INSERT INTO account_quota(account_id, windows, read_at, tried_at, error) VALUES(?, ?, ?, ?, '')
		ON CONFLICT(account_id) DO UPDATE SET windows = excluded.windows, read_at = excluded.read_at,
			tried_at = excluded.tried_at, error = ''
	`, accountID, string(b), at.Unix(), at.Unix())
	return err
}

// AccountQuotas lists every active account with its last reading, each
// agent's accounts in the order leases pick them.
func (p *SQLiteProvider) AccountQuotas(ctx context.Context) ([]AccountQuota, error) {
	rows, err := p.db.QueryContext(ctx, `
		SELECT a.id, a.name, a.agent, COALESCE(q.windows, '[]'), COALESCE(q.read_at, 0), COALESCE(q.tried_at, 0), COALESCE(q.error, '')
		FROM accounts a LEFT JOIN account_quota q ON q.account_id = a.id
		WHERE a.status = 'active' AND a.method NOT IN (?, ?)
		ORDER BY a.agent, a.priority DESC, a.id
	`, MethodCodexAPIKey, MethodClaudeAPIKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountQuota
	for rows.Next() {
		var q AccountQuota
		var windows string
		if err := rows.Scan(&q.AccountID, &q.Name, &q.Agent, &windows, &q.ReadAt, &q.TriedAt, &q.Error); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(windows), &q.Windows); err != nil {
			return nil, fmt.Errorf("account %s: quota windows: %w", q.AccountID, err)
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// LeaseAccount leases one named active account for a quota read, cooling
// down or not (a rate-limited account is the one whose reset is wanted).
// It takes one of the account's slots like a session: ErrAccountBusy when
// sessions hold them all. No user is charged for what the read spends.
func (p *SQLiteProvider) LeaseAccount(ctx context.Context, accountID string) (*AccountLease, error) {
	var r accountRow
	err := p.db.QueryRowContext(ctx, `
		SELECT id, agent, method, config_dir, creds_enc, env_enc, proxy_url_enc, max_concurrency, priority
		FROM accounts WHERE id = ? AND status = 'active'
	`, accountID).Scan(&r.id, &r.agent, &r.method, &r.configDir, &r.credsEnc, &r.envEnc, &r.proxyEnc, &r.maxConcurrency, &r.priority)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoAccount
	}
	if err != nil {
		return nil, err
	}
	if IsAPIKeyMethod(r.method) {
		return nil, ErrNoAccount // billed per token: no subscription quota
	}
	var creds map[string][]byte
	if len(r.credsEnc) > 0 {
		if err := p.openJSON(r.credsEnc, &creds); err != nil {
			return nil, fmt.Errorf("decrypt credentials: %w", err)
		}
	}
	var env map[string]string
	if len(r.envEnc) > 0 {
		if err := p.openJSON(r.envEnc, &env); err != nil {
			return nil, fmt.Errorf("decrypt env: %w", err)
		}
	}
	var proxyURL string
	if len(r.proxyEnc) > 0 {
		plain, err := p.box.Open(r.proxyEnc)
		if err != nil {
			return nil, fmt.Errorf("decrypt proxy_url: %w", err)
		}
		proxyURL = string(plain)
	}

	leaseID, err := crypto.RandomHex(12)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reapExpiredLocked(now)
	if p.activeCount[r.id] >= r.maxConcurrency {
		return nil, ErrAccountBusy
	}
	exp := now.Add(p.leaseTTL)
	p.activeByLease[leaseID] = &activeLease{leaseID: leaseID, accountID: r.id, agent: r.agent, expiresAt: exp}
	p.activeCount[r.id]++
	return &AccountLease{
		LeaseID:     leaseID,
		AccountID:   r.id,
		Agent:       r.agent,
		Method:      r.method,
		ConfigDir:   r.configDir,
		Credentials: creds,
		Env:         env,
		ProxyURL:    proxyURL,
		ExpiresAt:   exp,
	}, nil
}
