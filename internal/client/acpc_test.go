package client

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/yama-lei/sub2agent/internal/config"
)

type acpcFile struct {
	Agent  string `toml:"agent"`
	Agents []struct {
		Slug    string   `toml:"slug"`
		Command string   `toml:"command"`
		Args    []string `toml:"args"`
	} `toml:"agents"`
}

// TestACPCConfigStartsSubACP: every generated acpc agent runs `sub acp`,
// with odd paths quoted, and the model only goes to the chosen agent.
func TestACPCConfigStartsSubACP(t *testing.T) {
	self := `/opt/my "sub"\bin/sub`
	var f acpcFile
	if _, err := toml.Decode(ACPCConfig(self, "codex", "gpt-5", "/home/u/.config/sub2agent/config.toml"), &f); err != nil {
		t.Fatal(err)
	}
	if f.Agent != "sub-codex" || len(f.Agents) != 2 {
		t.Fatalf("got %+v", f)
	}
	for _, a := range f.Agents {
		if a.Command != self || a.Args[0] != "acp" || "sub-"+a.Args[1] != a.Slug {
			t.Fatalf("agent %+v", a)
		}
		hasModel := strings.Contains(strings.Join(a.Args, " "), "--model gpt-5")
		if hasModel != (a.Slug == "sub-codex") {
			t.Fatalf("model on %s: %v", a.Slug, a.Args)
		}
	}
}

// TestRunACPCLaunchesAcpcWithPrivateConfig runs a stand-in acpc and checks
// its argv, its ACPC_CONFIG, the exit code, and that the config is removed.
func TestRunACPCLaunchesAcpcWithPrivateConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in")
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	stub := filepath.Join(dir, "acpc")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + out + ".args\ncp \"$ACPC_CONFIG\" " + out + ".toml\necho \"$ACPC_CONFIG\" > " + out + ".path\nexit 7\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	code, err := RunACPC(config.ClientConfig{Token: "sub_k_test"}, ACPCOptions{
		Agent: "claude", Cwd: "/work", Binary: stub, Self: "/bin/sub",
		Args: []string{"--yolo", "hello"}, ConfigPath: "cfg.toml",
	})
	if err != nil || code != 7 {
		t.Fatalf("code %d err %v", code, err)
	}
	args, _ := os.ReadFile(out + ".args")
	if got := strings.Fields(string(args)); strings.Join(got, " ") != "-C /work --yolo hello" {
		t.Fatalf("argv %q", got)
	}
	var f acpcFile
	if _, err := toml.DecodeFile(out+".toml", &f); err != nil {
		t.Fatal(err)
	}
	abs, _ := filepath.Abs("cfg.toml")
	if f.Agent != "sub-claude" || strings.Join(f.Agents[0].Args, " ") != "acp claude --config "+abs {
		t.Fatalf("config %+v", f)
	}
	path, _ := os.ReadFile(out + ".path")
	if _, err := os.Stat(strings.TrimSpace(string(path))); !os.IsNotExist(err) {
		t.Fatalf("generated config left behind: %v", err)
	}
}

// TestRunACPCRefusesWithoutKey: no key, no acpc start.
func TestRunACPCRefusesWithoutKey(t *testing.T) {
	_, err := RunACPC(config.ClientConfig{}, ACPCOptions{Binary: "/nonexistent", Self: "/bin/sub"})
	if err == nil || !strings.Contains(err.Error(), "not set up yet") {
		t.Fatalf("err %v", err)
	}
}
