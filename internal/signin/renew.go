package signin

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
)

// RenewAgents are the agents whose stored sign-ins the server renews.
// Claude Code renews its own; a setup-token needs none.
var RenewAgents = []string{"codex", "agy"}

// Renewer renews a stored sign-in through the account's proxy. Unless
// force is set, it renews only a sign-in that is due: one whose access
// token runs out soon (and, for codex, one ChatGPT would soon stop taking
// without a refresh). A session is then seeded with a token it has no
// reason to refresh, so a token that rotates isn't spent in a sandbox
// that may never hand the new one back.
func (m *Manager) Renewer(force bool) controlplane.RenewFunc {
	return func(ctx context.Context, s controlplane.StoredSignIn) (map[string][]byte, error) {
		var file string
		var due func([]byte, time.Time) (bool, error)
		var renew func(context.Context, []byte) ([]byte, error)
		renewable := func([]byte) bool { return true }
		switch s.Agent {
		case "codex":
			file, due, renewable = CodexAuthFile, codexRenewDue, codexRenewable
			renew = func(ctx context.Context, raw []byte) ([]byte, error) {
				c, err := m.Client(s.ProxyURL)
				if err != nil {
					return nil, err
				}
				return renewCodex(ctx, c, m.Endpoints.CodexToken, raw, "keepalive")
			}
		case "agy":
			if _, err := antigravityClientSecret(); err != nil {
				return nil, nil // Google's refresh token doesn't rotate; agy refreshes it inside the sandbox
			}
			file, due = AgyTokenFile, agyRenewDue
			renew = func(ctx context.Context, raw []byte) ([]byte, error) {
				c, err := m.Client(s.ProxyURL)
				if err != nil {
					return nil, err
				}
				return renewAgy(ctx, c, m.Endpoints.GoogleToken, raw)
			}
		default:
			return nil, nil
		}
		raw, ok := s.Credentials[file]
		if !ok {
			return nil, nil // an account from a config dir: its CLI renews it
		}
		if !renewable(raw) {
			return nil, nil // an API key: nothing to renew with
		}
		if !force {
			d, err := due(raw, time.Now())
			if err != nil {
				return nil, err
			}
			if !d {
				return nil, nil
			}
		}
		b, err := renew(ctx, raw)
		if err != nil {
			return nil, err
		}
		return map[string][]byte{file: b}, nil
	}
}

// Renews is what Keepalive renews with.
type Renews interface {
	AccountsToRenew(ctx context.Context, agents []string, before time.Time) ([]string, error)
	RenewSignIn(ctx context.Context, accountID string, renew controlplane.RenewFunc) (map[string][]byte, error)
}

// KeepaliveAge is how long a stored sign-in goes unrenewed before
// Keepalive renews it: ChatGPT stops taking a refresh token unused for
// longer than a few weeks, and an idle pool account must not lapse.
var KeepaliveAge = 8 * 24 * time.Hour

// Keepalive renews, every interval until ctx ends, the stored sign-ins
// left unrenewed for KeepaliveAge, one at a time.
func (m *Manager) Keepalive(ctx context.Context, store Renews, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		m.keepaliveOnce(ctx, store)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (m *Manager) keepaliveOnce(ctx context.Context, store Renews) {
	ids, err := store.AccountsToRenew(ctx, RenewAgents, time.Now().Add(-KeepaliveAge))
	if err != nil {
		log.Printf("sub2agentd: listing sign-ins to renew: %v", err)
		return
	}
	for i, id := range ids {
		if i > 0 {
			select { // spread the renewals out a little
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
		rctx, cancel := context.WithTimeout(ctx, time.Minute)
		_, err := store.RenewSignIn(rctx, id, m.Renewer(true))
		cancel()
		var refused *controlplane.Refused
		switch {
		case errors.As(err, &refused):
			log.Printf("sub2agentd: account %s is signed out and disabled: %s", id, refused.Msg)
		case err != nil:
			log.Printf("sub2agentd: renewing account %s: %v", id, err)
		}
	}
}
