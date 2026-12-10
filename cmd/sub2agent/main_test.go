package main

import "testing"

func TestProgNameFromNpmLauncher(t *testing.T) {
	cases := []struct{ argv0, env, want string }{
		{"/usr/lib/node_modules/@sub2agent/linux-x64/bin/sub2agent", "sub", "sub"},
		{"/usr/local/bin/sub", "", "sub"},
		{"/opt/npm/bin/sub2agent.exe", "", "sub2agent"},
		{"", "", "sub"},
	}
	for _, c := range cases {
		if got := progName(c.argv0, c.env); got != c.want {
			t.Errorf("progName(%q, %q) = %q, want %q", c.argv0, c.env, got, c.want)
		}
	}
}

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
