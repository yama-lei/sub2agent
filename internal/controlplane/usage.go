package controlplane

import (
	"context"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// DayStart is the start of t's UTC day: budgets and usage days use it.
func DayStart(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }

// UserIdentity returns the user's name and email (email may be "").
func (p *SQLiteProvider) UserIdentity(ctx context.Context, userID string) (name, email string, err error) {
	err = p.db.QueryRowContext(ctx, `SELECT name, COALESCE(email, '') FROM users WHERE id = ?`, userID).Scan(&name, &email)
	return name, email, err
}

// SpentSince sums the user's cost_usd from since on.
func (p *SQLiteProvider) SpentSince(ctx context.Context, userID string, since time.Time) (float64, error) {
	var spent float64
	err := p.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(cost_usd), 0) FROM usage_logs WHERE user_id = ? AND created_at >= ?`,
		userID, since.Unix(),
	).Scan(&spent)
	return spent, err
}

// AgentReady reports whether an active account for agent is free of
// cooldown at now. It says nothing about how many there are.
func (p *SQLiteProvider) AgentReady(ctx context.Context, agent string, now time.Time) (bool, error) {
	var n int
	err := p.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM accounts WHERE agent = ? AND status = 'active' AND cooldown_until <= ?`,
		agent, now.Unix(),
	).Scan(&n)
	return n > 0, err
}

// UsageSince totals the user's usage from since on, by UTC day (only days
// with rows; YYYY-MM-DD) and by agent and model, costliest first.
func (p *SQLiteProvider) UsageSince(ctx context.Context, userID string, since time.Time) (map[string]proto.UsageTotals, []proto.UsageModel, error) {
	const sums = `COALESCE(SUM(turns),0), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_create),0), COALESCE(SUM(cost_usd),0)`
	rows, err := p.db.QueryContext(ctx, `
		SELECT strftime('%Y-%m-%d', created_at, 'unixepoch') AS day, `+sums+`
		FROM usage_logs WHERE user_id = ? AND created_at >= ?
		GROUP BY day`, userID, since.Unix())
	if err != nil {
		return nil, nil, err
	}
	days := map[string]proto.UsageTotals{}
	for rows.Next() {
		var d string
		var t proto.UsageTotals
		if err := rows.Scan(&d, &t.Turns, &t.InputTokens, &t.OutputTokens, &t.CacheRead, &t.CacheCreate, &t.CostUSD); err != nil {
			rows.Close()
			return nil, nil, err
		}
		days[d] = t
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	rows, err = p.db.QueryContext(ctx, `
		SELECT agent, model, `+sums+`
		FROM usage_logs WHERE user_id = ? AND created_at >= ?
		GROUP BY agent, model
		ORDER BY SUM(cost_usd) DESC, agent, model`, userID, since.Unix())
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	models := []proto.UsageModel{}
	for rows.Next() {
		var m proto.UsageModel
		if err := rows.Scan(&m.Agent, &m.Model, &m.Turns, &m.InputTokens, &m.OutputTokens, &m.CacheRead, &m.CacheCreate, &m.CostUSD); err != nil {
			return nil, nil, err
		}
		models = append(models, m)
	}
	return days, models, rows.Err()
}
