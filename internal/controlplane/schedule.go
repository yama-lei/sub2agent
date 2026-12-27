package controlplane

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
)

const (
	// longestWindow is the longest allowance window a vendor has. No limit
	// lasts longer, with a day to spare for clocks that differ.
	longestWindow = 7 * 24 * time.Hour
	maxCooldown   = longestWindow + 24*time.Hour

	// unknownQuota ranks an account without a reading in the middle: before
	// the ones known to run out, after the ones known to be fresh.
	unknownQuota = 50.0
)

// CoolDown keeps new leases off a rate-limited account until resetsAt, the
// vendor's word. Without a believable one it is the reset of the windows
// the last reading shows used up, else cooldownDur. It never shortens a
// cooldown, and leaves the account's leases alone.
func (p *SQLiteProvider) CoolDown(ctx context.Context, accountID string, resetsAt time.Time) error {
	now := time.Now()
	if !believableReset(resetsAt, now) {
		windows, _, err := p.lastQuota(ctx, accountID)
		if err != nil {
			log.Printf("sub2agentd: cooling account %s down without its quota reading: %v", accountID, err)
		}
		resetsAt = exhaustedUntil(windows, now)
	}
	if resetsAt.IsZero() {
		resetsAt = now.Add(p.cooldownDur)
	}
	_, err := p.db.ExecContext(ctx,
		`UPDATE accounts SET cooldown_until = MAX(cooldown_until, ?), last_error = ?, updated_at = ? WHERE id = ?`,
		resetsAt.Unix(), string(ReleaseRateLimited), now.Unix(), accountID)
	return err
}

func believableReset(t, now time.Time) bool {
	return t.After(now) && !t.After(now.Add(maxCooldown))
}

// lastQuota is an account's last good reading; none is no error.
func (p *SQLiteProvider) lastQuota(ctx context.Context, accountID string) (windows []proto.QuotaWindow, readAt int64, err error) {
	var raw string
	err = p.db.QueryRowContext(ctx, `SELECT windows, read_at FROM account_quota WHERE account_id = ?`, accountID).Scan(&raw, &readAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if err := json.Unmarshal([]byte(raw), &windows); err != nil {
		return nil, 0, fmt.Errorf("quota windows: %w", err)
	}
	return windows, readAt, nil
}

// exhaustedUntil is when the last of the used-up windows resets; zero when
// none is known to. A window of one model or model group does not count:
// the account still serves the others.
func exhaustedUntil(windows []proto.QuotaWindow, now time.Time) time.Time {
	var until time.Time
	for _, w := range windows {
		if w.Group != "" || strings.HasPrefix(w.Name, "weekly_") || w.UsedPercent < 100 {
			continue
		}
		if t := time.Unix(w.ResetsAt, 0); believableReset(t, now) && t.After(until) {
			until = t
		}
	}
	return until
}

// quotaLeft is the percentage left in the tightest window of a reading
// taken at readAt. A window whose reset has passed is full again; one that
// never named its reset counts as past it once no window is that long.
func quotaLeft(windows []proto.QuotaWindow, readAt int64, now time.Time) float64 {
	if len(windows) == 0 {
		return unknownQuota
	}
	left := 100.0
	for _, w := range windows {
		resets := w.ResetsAt
		if resets == 0 {
			resets = time.Unix(readAt, 0).Add(longestWindow).Unix()
		}
		if resets > now.Unix() {
			left = min(left, 100-w.UsedPercent)
		}
	}
	return left
}

// rankLocked orders lease candidates: accounts known to be used up come last,
// as their reading may be out of date. Then priority, the most quota left,
// the smallest share of slots in use, and id. p.mu is held.
func (p *SQLiteProvider) rankLocked(candidates []accountRow) {
	slices.SortFunc(candidates, func(a, b accountRow) int {
		if a.spent != b.spent {
			if a.spent {
				return 1
			}
			return -1
		}
		return cmp.Or(
			cmp.Compare(b.priority, a.priority),
			cmp.Compare(b.quotaLeft, a.quotaLeft),
			// used/max of one against the other, without dividing.
			cmp.Compare(p.activeCount[a.id]*b.maxConcurrency, p.activeCount[b.id]*a.maxConcurrency),
			cmp.Compare(a.id, b.id),
		)
	})
}
