package proto

// Account endpoints the client launcher reads (dev-docs/spec.md §3.6).
// Both take the API key as a Bearer token and answer for its owner only.
const (
	MePath    = "/v1/me"
	UsagePath = "/v1/usage"

	// UsageMaxDays bounds GET /v1/usage?days=N; UsageDefaultDays is N when absent.
	UsageMaxDays     = 90
	UsageDefaultDays = 7
)

// MeResponse is GET /v1/me.
type MeResponse struct {
	User  string `json:"user"`
	Email string `json:"email,omitempty"`
	Admin bool   `json:"admin"`
	// DailyBudgetUSD is the user's daily limit; 0 means none.
	DailyBudgetUSD float64 `json:"daily_budget_usd"`
	SpentTodayUSD  float64 `json:"spent_today_usd"`
	// DayStart is when today began (UTC, unix seconds): budgets reset then.
	DayStart int64         `json:"day_start"`
	Agents   []AgentStatus `json:"agents"`
}

// AgentStatus says whether the key may run an agent, and whether the
// server has an account ready for it now. Ready is never true when
// Allowed is false.
type AgentStatus struct {
	Name    string `json:"name"`
	Allowed bool   `json:"allowed"`
	Ready   bool   `json:"ready"`
}

// UsageTotals sums usage_logs rows; each row is one reported turn.
type UsageTotals struct {
	Turns        int64   `json:"turns"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CacheRead    int64   `json:"cache_read"`
	CacheCreate  int64   `json:"cache_create"`
	CostUSD      float64 `json:"cost_usd"`
}

// UsageDay is one UTC day; Date is YYYY-MM-DD.
type UsageDay struct {
	Date string `json:"date"`
	UsageTotals
}

// UsageModel is the total for one agent and model over the whole range.
type UsageModel struct {
	Agent string `json:"agent"`
	Model string `json:"model"`
	UsageTotals
}

// UsageResponse is GET /v1/usage?days=N: every day from Since to today,
// oldest first and zero-filled, and per-model totals, costliest first.
type UsageResponse struct {
	Since  int64        `json:"since"`
	Days   []UsageDay   `json:"days"`
	Models []UsageModel `json:"models"`
}
