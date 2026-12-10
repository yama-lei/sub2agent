package controlplane

import (
	"context"
	"testing"
)

func TestNormalizeEndpointKeepsAnHTTPSBaseURL(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"https://relay.example", "https://relay.example"},
		{" https://relay.example/v1/ ", "https://relay.example/v1"},
		{"https://relay.example:8443/openai", "https://relay.example:8443/openai"},
		{"http://localhost:4000/v1", "http://localhost:4000/v1"},
		{"http://127.0.0.1:4000", "http://127.0.0.1:4000"},
		{"http://[::1]:4000/v1", "http://[::1]:4000/v1"},
		{"", ""},
	} {
		got, err := NormalizeEndpoint(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("NormalizeEndpoint(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

// An endpoint receives every request of the account, its API key included:
// a plain-http address anywhere but this machine is refused, and so is
// anything that is not a base URL.
func TestNormalizeEndpointRefusesToSendAKeyInTheClear(t *testing.T) {
	for _, in := range []string{
		"http://relay.example/v1",
		"http://10.0.0.5:4000/v1",
		"relay.example/v1",
		"ftp://relay.example/v1",
		"https://user:pass@relay.example/v1",
		"https://relay.example/v1?key=1",
		"https://relay.example/v1#frag",
		"https://",
	} {
		if got, err := NormalizeEndpoint(in); err == nil {
			t.Errorf("NormalizeEndpoint(%q) = %q, want an error", in, got)
		}
	}
}

// Rotating an account's API key keeps the endpoint unless the replacement
// names one: a relay address must not fall back to the vendor just because
// the key changed.
func TestReplacingAnAPIKeyKeepsTheAccountsEndpoint(t *testing.T) {
	ctx := context.Background()
	p := openTestStore(t)
	id, _, err := p.SaveSignIn(ctx, SaveSignInParams{
		SignedIn: SignedIn{
			Agent: "claude", Identity: "apikey:one", Method: MethodClaudeAPIKey,
			Env: map[string]string{"ANTHROPIC_API_KEY": "sk-ant-api01-one", "ANTHROPIC_BASE_URL": "https://relay.example/v1"},
		},
		Name: "metered",
	})
	if err != nil {
		t.Fatal(err)
	}
	replace := func(env map[string]string) StoredSignIn {
		t.Helper()
		if _, _, err := p.SaveSignIn(ctx, SaveSignInParams{
			SignedIn:  SignedIn{Agent: "claude", Identity: "apikey:two", Method: MethodClaudeAPIKey, Env: env},
			ReplaceID: id,
		}); err != nil {
			t.Fatalf("rotate: %v", err)
		}
		stored, err := p.SignInOf(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}

	stored := replace(map[string]string{"ANTHROPIC_API_KEY": "sk-ant-api01-two"})
	if stored.Env["ANTHROPIC_API_KEY"] != "sk-ant-api01-two" {
		t.Errorf("rotation did not store the new key: %v", stored.Env)
	}
	if stored.Env["ANTHROPIC_BASE_URL"] != "https://relay.example/v1" {
		t.Errorf("rotation dropped the endpoint: %v", stored.Env)
	}

	stored = replace(map[string]string{"ANTHROPIC_API_KEY": "sk-ant-api01-three", "ANTHROPIC_BASE_URL": "https://other.example/v1"})
	if stored.Env["ANTHROPIC_BASE_URL"] != "https://other.example/v1" {
		t.Errorf("rotation ignored the new endpoint: %v", stored.Env)
	}
	if stored.Env["ANTHROPIC_API_KEY"] != "sk-ant-api01-three" {
		t.Errorf("rotation did not store the third key: %v", stored.Env)
	}
}
