package pricing

import (
	"math"
	"testing"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestCostUsesListPricesAndContextTier(t *testing.T) {
	// claude-opus-5-5: $4 in, $20 out, $0.2 cache read, $5 cache write.
	got, ok := Cost("claude-opus-5-5", 1_000_000, 100_000, 2_000_000, 10_000)
	if !ok || !near(got, 4+2+0.4+0.05) {
		t.Fatalf("opus cost = %v, %v", got, ok)
	}
	// gpt-6-luna: $0.1 in, $0.5 out; over 272k prompt tokens $0.2/$0.75.
	small, _ := Cost("gpt-6-luna", 100_000, 10_000, 0, 0)
	if !near(small, 0.01+0.005) {
		t.Fatalf("luna small = %v", small)
	}
	big, _ := Cost("gpt-6-luna", 300_000, 10_000, 0, 0)
	if !near(big, 0.06+0.0075) {
		t.Fatalf("luna past its context tier = %v", big)
	}
}

func TestModelNamesAsCLIsWriteThem(t *testing.T) {
	for _, m := range []string{
		"claude-opus-5-5",
		"claude-opus-5-5[1m]",
		"anthropic/claude-opus-5-5",
		"claude-opus-5-5-medium", // agy appends the effort
		"claude-opus-5-5-20261001",
		"gemini-4-neon",
		"gpt-6.2-sol",
	} {
		if !Known(m) {
			t.Errorf("%q has no price", m)
		}
	}
	if c, ok := Cost("no-such-model", 1000, 1000, 0, 0); ok || c != 0 {
		t.Fatalf("unknown model priced: %v %v", c, ok)
	}
	// A cache write on a model with no cache_write price costs its input.
	c, _ := Cost("gemini-4-neon", 0, 0, 0, 1_000_000)
	if !near(c, 3) {
		t.Fatalf("gemini cache write = %v", c)
	}
}
