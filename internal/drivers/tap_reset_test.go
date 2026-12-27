package drivers

import (
	"testing"
	"time"
)

// The tap's log is written inside the sandbox: a session must not be able
// to take an account from everyone for longer than maxCooldown.
func TestRateLimitResetIsReadAndBounded(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, c := range []struct {
		limits map[string]string
		want   time.Time
	}{
		{nil, time.Time{}},
		{map[string]string{"retry-after": "nonsense"}, time.Time{}},
		{map[string]string{"retry-after": "600"}, now.Add(10 * time.Minute)},
		{map[string]string{"anthropic-ratelimit-unified-reset": "1800003600", "retry-after": "5"}, now.Add(time.Hour)},
		{map[string]string{"anthropic-ratelimit-unified-reset": "1700000000"}, time.Time{}},
		{map[string]string{"anthropic-ratelimit-unified-reset": "9223372036854775807"}, now.Add(maxCooldown)},
		{map[string]string{"retry-after": "2000000000"}, now.Add(maxCooldown)},
	} {
		if got := limitReset(c.limits, now); !got.Equal(c.want) {
			t.Errorf("limitReset(%v) = %v, want %v", c.limits, got, c.want)
		}
	}
}
