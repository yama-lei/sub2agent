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
