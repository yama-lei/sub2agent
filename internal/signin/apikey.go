package signin

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/yama-lei/sub2agent/internal/controlplane"
)

// apiKeySignIn keeps a vendor API key (and, optionally, the endpoint that
// key is spent at) as an account of its own. The endpoint is "" for the
// vendor's own API.
func apiKeySignIn(agent, text, endpoint string) (controlplane.SignedIn, error) {
	key := strings.TrimSpace(text)
	if len(key) < 20 || len(key) > 4096 || strings.ContainsFunc(key, func(r rune) bool { return r < '!' || r > '~' }) {
		return controlplane.SignedIn{}, errors.New("enter a single vendor API key")
	}
	baseURL, err := controlplane.NormalizeEndpoint(endpoint)
	if err != nil {
		return controlplane.SignedIn{}, err
	}
	s := controlplane.SignedIn{Identity: fmt.Sprintf("apikey:%x", sha256.Sum256([]byte(key)))}
	if baseURL != "" {
		if v := controlplane.EndpointEnv(agent); v != "" {
			s.Env = map[string]string{v: baseURL}
		}
	}
	switch agent {
	case "codex":
		if !strings.HasPrefix(key, "sk-") || strings.HasPrefix(key, "sk-ant-") {
			return controlplane.SignedIn{}, errors.New("enter an OpenAI Platform API key")
		}
		raw, err := json.Marshal(map[string]string{"auth_mode": "apikey", "OPENAI_API_KEY": key})
		if err != nil {
			return controlplane.SignedIn{}, err
		}
		s.Credentials = map[string][]byte{CodexAuthFile: raw}
	case "claude":
		if !strings.HasPrefix(key, "sk-ant-api") {
			return controlplane.SignedIn{}, errors.New("enter a Claude Console API key")
		}
		if s.Env == nil {
			s.Env = map[string]string{}
		}
		s.Env["ANTHROPIC_API_KEY"] = key
	default:
		return controlplane.SignedIn{}, errors.New("this agent has no vendor API key sign-in method")
	}
	return s, nil
}
