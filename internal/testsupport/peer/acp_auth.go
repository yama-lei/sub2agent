package peer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/acp"
	"github.com/yama-lei/sub2agent/internal/config"
)

// sub2agent's own sign-in over ACP (dev-docs/spec.md §13.7). `sub acp`
// answers initialize and this method itself, before any cloud connection, so
// a fresh machine can find out how to sign in. The vendor agent never sees
// sub2agent's sign-in, and sub2agent's key never reaches the vendor agent.
const (
	// LoginMethodID is the auth method `sub acp` adds to every initialize.
	LoginMethodID = "sub2agent-login"
	// LoginFlag is what a terminal-auth client appends to the `sub acp`
	// command line to run the interactive sign-in.
	LoginFlag = "--login"
	// CodeAuthRequired is ACP's "authentication required" error.
	CodeAuthRequired = -32000
)

// loginMethod is sub2agent's entry in authMethods. A client that can run a
// terminal command gets the interactive sign-in; any other client gets an
// agent method whose authenticate explains the setup command.
func loginMethod(terminal bool) map[string]any {
	if terminal {
		return map[string]any{
			"type":        "terminal",
			"id":          LoginMethodID,
			"name":        "Sign in to sub2agent",
			"description": "Enter your sub2agent server and API key in a terminal.",
			"args":        []string{LoginFlag},
			"env":         map[string]string{},
		}
	}
	return map[string]any{
		"id":          LoginMethodID,
		"name":        "Sign in to sub2agent",
		"description": "Run `sub init --server https://<your server> --token sub_k_...` in a terminal, then retry.",
	}
}

// setupHint is the message for protected work without a usable key.
func setupHint(path string, cause error) string {
	msg := "Authentication required: sign in to sub2agent. Run `sub init --server https://<your server> --token sub_k_...`"
	if path != "" {
		msg += " (writes " + path + ")"
	}
	msg += ", then retry."
	if cause != nil {
		msg += " " + cause.Error()
	}
	return msg
}

// wantsTerminalAuth reads clientCapabilities.auth.terminal from initialize.
func wantsTerminalAuth(params json.RawMessage) bool {
	var p struct {
		ClientCapabilities struct {
			Auth struct {
				Terminal bool `json:"terminal"`
			} `json:"auth"`
		} `json:"clientCapabilities"`
	}
	return json.Unmarshal(params, &p) == nil && p.ClientCapabilities.Auth.Terminal
}

// localInitialize is `sub acp`'s own answer to initialize while there is no
// cloud connection: ACP v1, no session features, and the sign-in method.
func localInitialize(id json.RawMessage, terminal bool, version string) []byte {
	return acp.Encode(acp.Response(id, map[string]any{
		"protocolVersion": 1,
		"agentCapabilities": map[string]any{
			"loadSession":        false,
			"promptCapabilities": map[string]any{},
			"mcpCapabilities":    map[string]any{},
		},
		"authMethods": []any{loginMethod(terminal)},
		"agentInfo":   map[string]any{"name": "sub2agent", "title": "sub2agent", "version": version},
	}))
}

// withLoginMethod adds sub2agent's sign-in to the vendor agent's
// initialize result, so a configured tunnel can still switch identity.
func withLoginMethod(raw []byte, terminal bool) []byte {
	m, err := acp.Parse(raw)
	if err != nil || m.Error != nil || len(m.Result) == 0 {
		return raw
	}
	var res map[string]json.RawMessage
	if json.Unmarshal(m.Result, &res) != nil || res == nil {
		return raw
	}
	var methods []json.RawMessage
	_ = json.Unmarshal(res["authMethods"], &methods)
	kept := methods[:0]
	for _, am := range methods {
		var h struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(am, &h) == nil && h.ID == LoginMethodID {
			continue // the vendor cannot claim sub2agent's method
		}
		kept = append(kept, am)
	}
	lm, _ := json.Marshal(loginMethod(terminal))
	res["authMethods"], _ = json.Marshal(append(kept, lm))
	m.Result, _ = json.Marshal(res)
	return acp.Encode(m)
}

// LoginOptions parameterizes ACPLogin.
type LoginOptions struct {
	ConfigPath string
	Out        io.Writer
	// Read prompts and reads one answer; secret answers are not echoed
	// when Read is backed by a terminal.
	Read func(prompt string) (string, error)
	// ReadSecret reads the API key without echo; nil uses Read.
	ReadSecret func(prompt string) (string, error)
	// Verify checks a key against a server; nil is FetchMe.
	Verify func(ctx context.Context, server, token string) (string, error)
}

func verifyWithMe(ctx context.Context, server, token string) (string, error) {
	me, err := FetchMe(ctx, server, token)
	if err != nil {
		return "", err
	}
	return me.User, nil
}

// ACPLogin is `sub acp --login`, the terminal sign-in an ACP client runs:
// ask for the server and API key, verify the key with the server, and only
// then write them. A cancelled or refused sign-in leaves the config as it
// was. A switch of server or user drops the transcript key, which belongs
// to the old identity (§7.2).
func ACPLogin(ctx context.Context, opts LoginOptions) error {
	if opts.Read == nil {
		return errors.New("sign-in needs a terminal")
	}
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	verify := opts.Verify
	if verify == nil {
		verify = verifyWithMe
	}
	old, err := config.ReadClientFile(opts.ConfigPath)
	if err != nil {
		return err
	}
	prompt := "sub2agent server"
	if old.Server != "" {
		prompt += " [" + old.Server + "]"
	}
	server, err := opts.Read(prompt + ": ")
	if err != nil {
		return fmt.Errorf("sign-in cancelled: %w", err)
	}
	server = strings.TrimSpace(server)
	if server == "" {
		server = old.Server
	}
	if _, err := SessionURL(server); err != nil {
		return err
	}
	readSecret := opts.ReadSecret
	if readSecret == nil {
		readSecret = opts.Read
	}
	token, err := readSecret("API key (sub_k_...): ")
	if err != nil {
		return fmt.Errorf("sign-in cancelled: %w", err)
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return errors.New("sign-in cancelled: no API key entered")
	}
	vctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	user, err := verify(vctx, server, token)
	if errors.Is(err, ErrNoAccountData) {
		return fmt.Errorf("%s cannot verify API keys (an older sub2agentd); nothing was saved. Use `sub init --server %s --token ...`", server, server)
	}
	if err != nil {
		return fmt.Errorf("the key was not accepted, nothing was saved: %w", err)
	}
	oldUser := ""
	if old.Token != "" && old.Server == server {
		oldUser, _ = verify(vctx, old.Server, old.Token)
	}
	sameIdentity := old.Server == server && oldUser != "" && oldUser == user
	if err := config.UpdateClient(opts.ConfigPath, func(c *config.ClientConfig) {
		c.Server, c.Token = server, token
		if !sameIdentity {
			c.Transcript.Key = ""
		}
	}); err != nil {
		return err
	}
	fmt.Fprintf(opts.Out, "Signed in to %s as %s. Saved to %s.\n", server, user, configName(opts.ConfigPath))
	if !sameIdentity && old.Transcript.Key != "" {
		fmt.Fprintln(opts.Out, "The transcript key belonged to the previous sign-in and was removed: run `sub login` to sync sessions again.")
	}
	return nil
}
