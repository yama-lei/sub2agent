package drivers

import (
	"fmt"
	"testing"
	"time"
)

// The tap logged when a limit ends, but nothing read it.
func TestTapReportsWhenARateLimitResets(t *testing.T) {
	now := time.Now()
	reset := now.Add(3 * time.Hour).Unix()
	at := time.Unix(reset, 0)
	for _, c := range []struct {
		name, limits string
		want         time.Time
	}{
		{"a used-up allowance", fmt.Sprintf(`{"anthropic-ratelimit-unified-status":"rejected","anthropic-ratelimit-unified-representative-claim":"five_hour","anthropic-ratelimit-unified-reset":"%d","retry-after":"30"}`, reset), at},
		{"a short burst inside the allowance", fmt.Sprintf(`{"anthropic-ratelimit-unified-status":"allowed","anthropic-ratelimit-unified-reset":"%d","retry-after":"30"}`, reset), now.Add(30 * time.Second)},
		{"only retry-after", `{"retry-after":"30"}`, now.Add(30 * time.Second)},
		{"one model's allowance", fmt.Sprintf(`{"anthropic-ratelimit-unified-status":"rejected","anthropic-ratelimit-unified-representative-claim":"seven_day_opus","anthropic-ratelimit-unified-reset":"%d","retry-after":"30"}`, reset), time.Time{}},
		{"nothing said", `{}`, time.Time{}},
		{"nonsense", `{"anthropic-ratelimit-unified-status":"rejected","anthropic-ratelimit-unified-reset":"soon","retry-after":"-5"}`, time.Time{}},
		{"a number no duration holds", `{"retry-after":"9223372036854775807"}`, now.Add(maxCooldown)},
	} {
		ev, ok := parseTapLine(`{"kind":"headers","status":429,"limits":` + c.limits + `}`)
		if !ok || !ev.RateLimited {
			t.Fatalf("%s: %+v %v", c.name, ev, ok)
		}
		if d := ev.ResetsAt.Sub(c.want); d < 0 || d > 5*time.Second || ev.ResetsAt.IsZero() != c.want.IsZero() {
			t.Errorf("%s: resets at %v, want %v", c.name, ev.ResetsAt, c.want)
		}
	}
	ev, ok := parseTapLine(fmt.Sprintf(`{"kind":"headers","status":200,"limits":{"anthropic-ratelimit-unified-reset":"%d"}}`, reset))
	if !ok || ev.RateLimited || !ev.ResetsAt.IsZero() {
		t.Errorf("a good answer: %+v %v", ev, ok)
	}
}
