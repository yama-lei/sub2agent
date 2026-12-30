package drivers

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The pages in docs/reference/harnesses say which version they were checked
// against. Upgrading a CLI in the Dockerfile means checking its page again.
func TestHarnessDocsFollowPinnedVersions(t *testing.T) {
	root := filepath.Join("..", "..")
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	dockerfile := read("Dockerfile")
	pinned := func(pattern string) string {
		m := regexp.MustCompile(pattern).FindStringSubmatch(dockerfile)
		if m == nil {
			t.Fatalf("the Dockerfile has nothing like %s", pattern)
		}
		return m[1]
	}
	piACP := pinned(`(?m)^ARG PI_ACP_VERSION=(\S+)$`)
	versions := map[string][]string{
		"agy":      nil, // not in the image
		"claude":   {pinned(`(?m)^ARG CLAUDE_AGENT_ACP_VERSION=(\S+)$`)},
		"codex":    {pinned(`(?m)^ARG CODEX_VERSION=(\S+)$`)},
		"omp":      {pinned(`oh-my-pi/releases/download/v([^/]+)/`)},
		"opencode": {pinned(`(?m)^ARG OPENCODE_VERSION=(\S+)$`)},
		"pi":       {pinned(`(?m)^ARG PI_VERSION=(\S+)$`), piACP},
	}
	for lang, label := range map[string]string{"docs": "核对版本", "docs/en": "Checked against"} {
		guide := read(lang + "/guide/self-host.md")
		for agent, want := range versions {
			page := lang + "/reference/harnesses/" + agent + ".md"
			_, line, ok := strings.Cut(read(page), "- "+label)
			line, _, _ = strings.Cut(line, "\n")
			if !ok || !regexp.MustCompile(`\d{4}-\d{2}-\d{2}`).MatchString(line) {
				t.Errorf("%s does not say when and against what it was checked", page)
			}
			for _, v := range want {
				if !strings.Contains(line, "`"+v+"`") {
					t.Errorf("the Dockerfile has %s %s, and %s was checked against%s", agent, v, page, line)
				}
				if agent != "claude" && agent != "codex" && !strings.Contains(guide, " "+v) {
					t.Errorf("%s/guide/self-host.md does not name %s %s", lang, agent, v)
				}
			}
		}
	}
}
