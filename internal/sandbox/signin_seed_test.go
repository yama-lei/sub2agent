package sandbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// agy in the sandbox has no D-Bus, so it reads its login from
// antigravity-oauth-token, not the keyring; the live run found it
// "Authentication required" because nothing seeded that file or wrote it back.
func TestAgyLoginIsSeededAsTokenFile(t *testing.T) {
	if !slices.Contains(CredentialFiles("agy"), AgyTokenFile) {
		t.Fatalf("CredentialFiles(agy) = %v, want %s so a refreshed token is stored", CredentialFiles("agy"), AgyTokenFile)
	}
	home := t.TempDir()
	tok := []byte(`{"token":{"access_token":"a","refresh_token":"r"},"auth_method":"consumer","id_token_email":"x@example.com"}`)
	if err := SeedAccountHome(home, "/work", "", "agy", map[string][]byte{AgyTokenFile: tok}, nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(home, AgyTokenFile))
	if err != nil || string(got) != string(tok) {
		t.Fatalf("token file = %q, %v", got, err)
	}
	// an account signed in from the web has no config dir to copy the
	// first-run marker from; without it agy stops at its setup wizard
	b, err := os.ReadFile(filepath.Join(home, ".gemini", "antigravity-cli", "cache", "onboarding.json"))
	if err != nil || !strings.Contains(string(b), `"onboardingComplete": true`) {
		t.Fatalf("onboarding marker = %q, %v", b, err)
	}
}

// codex keeps its login in the keyring when the account's config.toml
// says so, where the session can neither be seeded nor read back.
func TestCodexSeededConfigKeepsLoginInFile(t *testing.T) {
	for _, src := range []string{"", "keyring"} {
		home, dir := t.TempDir(), t.TempDir()
		srcDir := ""
		if src != "" {
			srcDir = dir
			if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(`cli_auth_credentials_store = "keyring"`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := SeedAccountHome(home, "/work", srcDir, "codex", map[string][]byte{CodexAuthFile: []byte(`{}`)}, nil); err != nil {
			t.Fatal(err)
		}
		var cfg map[string]any
		if _, err := toml.DecodeFile(filepath.Join(home, ".codex", "config.toml"), &cfg); err != nil {
			t.Fatalf("src=%q: %v", src, err)
		}
		if cfg["cli_auth_credentials_store"] != "file" {
			t.Fatalf("src=%q: cli_auth_credentials_store = %v, want file", src, cfg["cli_auth_credentials_store"])
		}
	}
}

// A Claude account signed in from the web has no host .claude.json; its
// profile comes with its sign-in.
func TestClaudeProfileComesFromSignIn(t *testing.T) {
	home := t.TempDir()
	acct := `{"emailAddress":"x@example.com","accountUuid":"u1"}`
	if err := SeedAccountHome(home, "/work", "", "claude", map[string][]byte{
		ClaudeCredentialsFile: []byte(`{"claudeAiOauth":{"accessToken":"a"}}`),
		ClaudeAccountFile:     []byte(acct),
	}, nil); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{".claude.json", ".claude/.claude.json"} {
		var m map[string]any
		b, _ := os.ReadFile(filepath.Join(home, p))
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if a, _ := m["oauthAccount"].(map[string]any); a["accountUuid"] != "u1" {
			t.Fatalf("%s oauthAccount = %v", p, m["oauthAccount"])
		}
	}
}

// Claude Code asks about ANTHROPIC_API_KEY on a fresh interactive HOME
// and defaults to declining it unless the admin's approval is seeded.
func TestClaudeAPIKeyApprovalSurvivesFreshHome(t *testing.T) {
	const key = "sk-ant-api03-test-key-for-claude-code-approval"
	home := t.TempDir()
	if err := SeedAccountHome(home, "/work", "", "claude", nil, map[string]string{"ANTHROPIC_API_KEY": key}); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{".claude.json", ".claude/.claude.json"} {
		var config struct {
			APIKeyResponses struct {
				Approved []string
				Rejected []string
			} `json:"customApiKeyResponses"`
		}
		raw, err := os.ReadFile(filepath.Join(home, rel))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(config.APIKeyResponses.Approved, []string{key[len(key)-20:]}) || len(config.APIKeyResponses.Rejected) != 0 {
			t.Errorf("%s lacks the key approval", rel)
		}
		if strings.Contains(string(raw), key) {
			t.Errorf("%s contains the whole key", rel)
		}
	}
}
