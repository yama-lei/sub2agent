package workspace

import (
	"testing"
	"time"
)

func TestCronNext(t *testing.T) {
	from := time.Date(2026, 12, 31, 23, 59, 30, 0, time.UTC)
	for spec, want := range map[string]string{
		"* * * * *":      "2027-01-01T00:00",
		"30 9 * * 1-5":   "2027-01-01T09:30", // a Friday
		"0 0 29 2 *":     "2028-02-29T00:00",
		"*/15 4 * * 0":   "2027-01-03T04:00",
		"0 12 13 * 5":    "2027-01-01T12:00", // either the 13th or a Friday
		"5,35 */6 * * *": "2027-01-01T00:05",
		"0 0 * * 7":      "2027-01-03T00:00",
	} {
		c, err := parseCron(spec)
		if err != nil {
			t.Fatal(spec, err)
		}
		if got := c.next(from).Format("2006-01-02T15:04"); got != want {
			t.Errorf("%s: %s, want %s", spec, got, want)
		}
	}
	for _, bad := range []string{"", "* * * *", "60 * * * *", "*/0 * * * *", "a * * * *", "5-1 * * * *", "* * 0 * *"} {
		if _, err := parseCron(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestNamesThatReachGitAreChecked(t *testing.T) {
	for _, b := range []string{"-x", "a..b", "a b", "a~1", "/a", "a/", "a.lock", "a@{1}", "a\nb", ""} {
		if validBranch(b) {
			t.Errorf("branch %q accepted", b)
		}
	}
	for _, b := range []string{"main", "release/1.2", "feat/x-y_z"} {
		if !validBranch(b) {
			t.Errorf("branch %q refused", b)
		}
	}
	for _, e := range []Environment{
		{Name: "a", Network: "open"},
		{Name: "a", Network: "custom", Hosts: []string{"http://x.example.com"}},
		{Name: "a", Network: "none", Env: map[string]string{"HOME": "/"}},
		{Name: "a", Network: "none", Env: map[string]string{"https_proxy": "x"}},
		{Name: "a", Network: "none", Env: map[string]string{"A=B": "x"}},
	} {
		if e.check() == nil {
			t.Errorf("environment %+v accepted", e)
		}
	}
	allow := hostList([]string{"example.com", "*.example.org"})
	for host, want := range map[string]bool{"example.com": true, "a.example.org": true, "example.org": false, "evilexample.com": false, "a.example.com": false, "xexample.org": false} {
		if allow(host) != want {
			t.Errorf("host %s: %v", host, !want)
		}
	}
}

func TestDiffFilesReadsRenames(t *testing.T) {
	files := parseDiffFiles("R100\x00old\x00new\x00M\x00b\x00", "0\t0\t\x00old\x00new\x00-\t-\tb\x00")
	if len(files) != 2 || files[0].Path != "new" || files[0].OldPath != "old" || !files[1].Binary {
		t.Fatalf("%+v", files)
	}
}
