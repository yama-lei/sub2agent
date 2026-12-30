package config

import (
	"path/filepath"
	"testing"
)

func TestEnvironmentIdentitySwitchNeverInheritsCloudSync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg := DefaultClient()
	cfg.Server = "wss://one"
	cfg.Token = "sub_k_one"
	cfg.Transcript.Sync = true
	if err := WriteDefaultClient(path, cfg); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		server, key, wantKey string
		sync                 bool
	}{
		{"wss://two", "", "", false},
		{"", "sub_k_two", "sub_k_two", false},
		{"wss://one", "sub_k_one", "sub_k_one", true},
	} {
		t.Setenv("SUB2AGENT_SERVER", tc.server)
		t.Setenv("SUB2AGENT_TOKEN", tc.key)
		got, err := LoadClient(path)
		if err != nil {
			t.Fatal(err)
		}
		if got.Token != tc.wantKey || got.Transcript.Sync != tc.sync {
			t.Error("identity change must not reuse the former identity's sign-in")
		}
	}
}
