package config

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestLoadClientAndServerTOML(t *testing.T) {
	dir := t.TempDir()
	clientPath := filepath.Join(dir, "client.toml")
	c0 := DefaultClient()
	c0.Server = "wss://gw.example.com/v1/session"
	c0.Token = "sub_k_test"
	c0.DefaultAgent = "codex"
	if err := WriteDefaultClient(clientPath, c0); err != nil {
		t.Fatalf("WriteDefaultClient: %v", err)
	}
	t.Setenv("SUB2AGENT_TOKEN", "sub_k_env_override")
	gotC, err := LoadClient(clientPath)
	if err != nil {
		t.Fatalf("LoadClient: %v", err)
	}
	if gotC.Server != c0.Server || gotC.DefaultAgent != "codex" || gotC.Token != "sub_k_env_override" {
		t.Fatalf("unexpected client config: %+v", gotC)
	}

	serverPath := filepath.Join(dir, "server.toml")
	raw := `
listen = "0.0.0.0:9443"
data_dir = "` + filepath.ToSlash(dir) + `"
idle_hibernate = "5m"

[database]
driver = "sqlite"
dsn = "` + filepath.ToSlash(filepath.Join(dir, "custom.db")) + `"

[sandbox]
engine = "none"
`
	if err := os.WriteFile(serverPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write server.toml: %v", err)
	}
	gotS, err := LoadServer(serverPath)
	if err != nil {
		t.Fatalf("LoadServer: %v", err)
	}
	if gotS.Listen != "0.0.0.0:9443" || gotS.Sandbox.Engine != "none" || gotS.IdleDuration() != 5*time.Minute {
		t.Fatalf("unexpected server config: %+v", gotS)
	}
}

// TestUnknownConfigKeyIsRejected pins a silent misconfiguration: a typo in
// a security setting (deny_path for deny_paths, blok_private_net) was
// ignored and the default stayed in force without a word.
func TestUnknownConfigKeyIsRejected(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "client.toml")
	if err := os.WriteFile(cli, []byte("[policy]\ndeny_path = [\"~/secrets\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClient(cli); err == nil || !strings.Contains(err.Error(), "policy.deny_path") {
		t.Errorf("client typo accepted: %v", err)
	}
	srv := filepath.Join(dir, "server.toml")
	if err := os.WriteFile(srv, []byte("[sandbox]\nengine = \"bwrap\"\nblok_private_net = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadServer(srv); err == nil || !strings.Contains(err.Error(), "sandbox.blok_private_net") {
		t.Errorf("server typo accepted: %v", err)
	}
}

// The config baked into the Docker image loads under the strict decoder:
// a misspelt key there would stop the container at start.
func TestDockerImageConfigLoads(t *testing.T) {
	cfg, err := LoadServer("../../deploy/docker/sub2agentd.toml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientDir == "" || cfg.Admin.Listen == "" || cfg.Sandbox.Engine != "bwrap" {
		t.Fatalf("image config = %+v", cfg)
	}
}

// Config files written while the client still asked before every write or
// command carry the retired [policy] keys; they must keep loading, and
// must not be written back.
func TestRetiredPolicyKeysStillLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.toml")
	raw := "[policy]\nmode = \"local-single\"\naccept_edits_in_cwd = true\nallow_prefixes = [\"go test\"]\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadClient(path)
	if err != nil {
		t.Fatalf("LoadClient: %v", err)
	}
	if cfg.Policy.Shell != ShellAllow {
		t.Fatalf("shell = %q, want the default %q", cfg.Policy.Shell, ShellAllow)
	}
	if err := UpdateClient(path, func(c *ClientConfig) { c.Server = "wss://example.test" }); err != nil {
		t.Fatalf("UpdateClient: %v", err)
	}
	out, _ := os.ReadFile(path)
	for _, k := range []string{"mode", "accept_edits_in_cwd", "allow_prefixes"} {
		if regexp.MustCompile(`(?m)^\s*` + k + ` =`).Match(out) {
			t.Errorf("retired key %s was written back:\n%s", k, out)
		}
	}
}

func TestUnknownShellPolicyIsRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.toml")
	if err := os.WriteFile(path, []byte("[policy]\nshell = \"ask\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClient(path); err == nil || !strings.Contains(err.Error(), "shell") {
		t.Fatalf("want a shell policy error, got %v", err)
	}
}

// An old config.toml without [terminal] keeps prediction adaptive, and an
// unknown mode fails load instead of silently picking one.
func TestTerminalPredictDefaultsAndRejectsUnknown(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.toml")
	if err := os.WriteFile(old, []byte("default_agent = \"codex\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadClient(old)
	if err != nil || c.Terminal.Predict != PredictAdaptive {
		t.Fatalf("predict = %q, %v", c.Terminal.Predict, err)
	}
	bad := filepath.Join(dir, "bad.toml")
	if err := os.WriteFile(bad, []byte("[terminal]\npredict = \"sometimes\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClient(bad); err == nil || !strings.Contains(err.Error(), "terminal.predict") {
		t.Fatalf("unknown predict mode accepted: %v", err)
	}
}

// A writer that sets a value the loader would refuse must fail and leave
// the file as it was: the launcher's settings tab writes through here.
func TestUpdateClientRefusesInvalidAndKeepsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := UpdateClient(path, func(c *ClientConfig) { c.Token = "sub_k_x" }); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	err := UpdateClient(path, func(c *ClientConfig) { c.Policy.Shell = "ask"; c.Token = "changed" })
	if err == nil || !strings.Contains(err.Error(), "shell") {
		t.Fatalf("invalid shell written: %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatalf("file changed after a refused update:\n%s", after)
	}
	if err := UpdateClient(path, func(c *ClientConfig) { c.Terminal.Predict = "sometimes" }); err == nil {
		t.Fatal("invalid predict written")
	}
	for _, ok := range []string{"", "20s", "1m30s"} {
		if err := ValidKeepalive(ok); err != nil {
			t.Errorf("ValidKeepalive(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"20", "-1s", "0s", "soon"} {
		if ValidKeepalive(bad) == nil {
			t.Errorf("ValidKeepalive(%q) accepted", bad)
		}
	}
}
