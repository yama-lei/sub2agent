package main

import "testing"

// A bare `sub` opens the launcher only on a terminal with nothing else
// asked for; `sub claude`, `--resume`, `--steal` and pipes keep the old path.
func TestBareSubOpensLauncherOnlyOnATerminal(t *testing.T) {
	cases := []struct {
		agent, resume  string
		steal, in, out bool
		want           bool
	}{
		{"", "", false, true, true, true},
		{"claude", "", false, true, true, false},
		{"", "abc", false, true, true, false},
		{"", "", true, true, true, false},
		{"", "", false, false, true, false},
		{"", "", false, true, false, false},
	}
	for _, c := range cases {
		if got := wantLauncher(c.agent, c.resume, c.steal, c.in, c.out); got != c.want {
			t.Errorf("wantLauncher(%+v) = %v, want %v", c, got, c.want)
		}
	}
}
