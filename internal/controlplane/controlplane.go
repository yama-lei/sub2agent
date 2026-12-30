// Package controlplane defines the server-side authentication, account pool
// scheduling, concurrency leasing, cooldown, and usage accounting interface.
// Phase 1 ships a self-contained built-in Provider driven by config.toml.
package controlplane

import (
	"context"
	"time"
)

// Principal represents an authenticated sub2agent caller.
type Principal struct {
	UserID        string
	KeyID         string
	AllowedAgents []string
	DailyBudget   float64
	Admin         bool // may use the admin portal
	Sync          bool // this key opens the transcript archive (EnableSync)
}

// LeaseRequest asks the ControlPlane for an upstream account bound to an agent.
type LeaseRequest struct {
	Principal     *Principal
	Agent         string // "claude", "codex", "gemini", "opencode", "pi", "agy"
	Model         string
	StickySession string
	ExcludeIDs    []string // account IDs to skip after rate-limit failover
}

// AccountLease carries the single leased account's ephemeral material for one sandbox.
type AccountLease struct {
	LeaseID     string
	AccountID   string
	Agent       string
	Method      string
	ConfigDir   string            // host account config dir (copied read-only/ephemerally into sandbox)
	Credentials map[string][]byte // optional ephemeral credential files to inject into sandbox
	Env         map[string]string // e.g. CLAUDE_CODE_OAUTH_TOKEN or ANTHROPIC_API_KEY
	ProxyURL    string            // http://, https://, or socks5://
	// Device is the machine the account appears to be on; nil from a
	// provider that keeps none (the session then makes a throwaway one).
	Device    *Device
	ExpiresAt time.Time
}

// UsageReport carries exact per-turn token usage captured passively on the server.
type UsageReport struct {
	SessionID string
	// UserID and AccountID are who the usage belongs to. Empty: the
	// lease's, which is unknown once the lease ended.
	UserID       string
	AccountID    string
	Agent        string
	Model        string
	InputTokens  int64
	OutputTokens int64
	CacheRead    int64
	CacheCreate  int64
	CostUSD      float64
	// Continued is more of a turn an earlier report counted.
	Continued bool
}

// ReleaseReason tells the ControlPlane why a lease ended so it can apply cooldowns.
type ReleaseReason string

const (
	ReleaseNormal      ReleaseReason = "normal"
	ReleaseIdleEvicted ReleaseReason = "idle_evicted"
	ReleaseRateLimited ReleaseReason = "rate_limited"
	ReleaseAuthFailed  ReleaseReason = "auth_failed"
	ReleaseError       ReleaseReason = "error"
)

// Provider is the control-plane contract used by sub2agentd.
type Provider interface {
	Authenticate(ctx context.Context, bearerToken string) (*Principal, error)
	AcquireLease(ctx context.Context, req LeaseRequest) (*AccountLease, error)
	// Heartbeat renews a lease; a lease not renewed within its TTL is freed.
	Heartbeat(ctx context.Context, leaseID string) error
	// StoreCredentials merges credential files a session's CLI refreshed
	// into the account's stored set (file by file, atomically), so the next
	// session starts from the newest token. It works after the lease ended.
	StoreCredentials(ctx context.Context, accountID string, files map[string][]byte) error
	ReportUsage(ctx context.Context, leaseID string, report UsageReport) error
	ReleaseLease(ctx context.Context, leaseID string, reason ReleaseReason) error
	// CoolDown keeps new leases off a rate-limited account until resetsAt,
	// or for as long as the provider judges when resetsAt is zero or not
	// believable. Leases already out stay as they are: their sessions go on
	// using the account, hold their slots and are still billed.
	CoolDown(ctx context.Context, accountID string, resetsAt time.Time) error
	// BudgetReached reports whether the user spent their daily budget, as
	// it is set now.
	BudgetReached(ctx context.Context, userID string) (bool, error)
}
