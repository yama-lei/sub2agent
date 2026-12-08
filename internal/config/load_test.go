package config

import (
	"os"
	"path/filepath"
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
