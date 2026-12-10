package signin

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/yama-lei/sub2agent/internal/controlplane"
)

func apiKeySignIn(agent, text string) (controlplane.SignedIn, error) {
	key := strings.TrimSpace(text)
	if len(key) < 20 || len(key) > 4096 || strings.ContainsFunc(key, func(r rune) bool { return r < '!' || r > '~' }) {
		return controlplane.SignedIn{}, errors.New("enter a single vendor API key")
	}
	s := controlplane.SignedIn{Identity: fmt.Sprintf("apikey:%x", sha256.Sum256([]byte(key)))}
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
		s.Env = map[string]string{"ANTHROPIC_API_KEY": key}
	default:
		return controlplane.SignedIn{}, errors.New("this agent has no vendor API key sign-in method")
	}
	return s, nil
}
