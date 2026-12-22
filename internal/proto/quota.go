package proto

// Account quota reads (GET /v1/quota, POST /v1/quota/refresh): the
// allowance windows of the accounts in the pool, as each agent's own CLI
// reported them (claude's /usage, agy usage, codex's rate limits).
const (
	QuotaPath        = "/v1/quota"
	QuotaRefreshPath = "/v1/quota/refresh"
)

// QuotaWindow is one allowance window of an account.
type QuotaWindow struct {
	// Group names the models a window covers where an account has more
	// than one set ("Gemini Models" in agy); empty when there is one.
	Group string `json:"group,omitempty"`
	// Name is the window: "5h", "weekly", or the CLI's own name for
	// another one (claude's "weekly_opus").
	Name        string  `json:"name"`
	UsedPercent float64 `json:"used_percent"`
	ResetsAt    int64   `json:"resets_at,omitempty"` // unix seconds; 0 unknown
}

// AccountQuota is the last reading of one account.
type AccountQuota struct {
	Agent string `json:"agent"`
	// Account is the account's name for an admin; others see "#1", "#2"
	// (its fixed place in the agent's pool), never the vendor sign-in.
	Account string        `json:"account"`
	ReadAt  int64         `json:"read_at,omitempty"`  // last good reading; 0 never
	TriedAt int64         `json:"tried_at,omitempty"` // last attempt
	Error   string        `json:"error,omitempty"`    // why the last attempt failed
	Windows []QuotaWindow `json:"windows"`
}

// QuotaResponse answers both quota requests.
type QuotaResponse struct {
	Accounts []AccountQuota `json:"accounts"`
}

// QuotaRefreshRequest asks for fresh readings (an admin's key only): of
// one account (by the name GET gave), of one agent's accounts, or, both
// empty, of every account.
type QuotaRefreshRequest struct {
	Agent   string `json:"agent,omitempty"`
	Account string `json:"account,omitempty"`
}
