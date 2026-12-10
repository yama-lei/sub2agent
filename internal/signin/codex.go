package signin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/sandbox"
)

// Codex CLI's own OAuth client and what it asks for (codex-rs login).
const (
	codexClientID      = "app_EMoamEEZ73f0CkXaXp7hrann"
	codexScopes        = "openid profile email offline_access api.connectors.read api.connectors.invoke"
	codexClientVersion = "0.169.1"
	codexRedirect      = "http://localhost:1455/auth/callback"
	// CodexAuthFile is where codex keeps its sign-in, under the sandbox home.
	CodexAuthFile = sandbox.CodexAuthFile
)

// codexDevicePollMisses is how many failed polls in a row end a device sign-in.
const codexDevicePollMisses = 5

func codexHeaders(h http.Header) {
	arch := map[string]string{"arm64": "arm64", "amd64": "x86_64"}[runtime.GOARCH]
	if arch == "" {
		arch = runtime.GOARCH
	}
	h.Set("originator", "codex_cli_rs")
	h.Set("User-Agent", "codex_cli_rs/"+codexClientVersion+" (Linux; "+arch+") xterm-256color")
}

func codexPost(ctx context.Context, c *http.Client, u string, body any) (int, []byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	codexHeaders(req.Header)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, out, nil
}

// startCodexDevice asks ChatGPT for a device code and waits, in the
// background, for it to be entered on ChatGPT's device page.
func startCodexDevice(f *flow) error {
	c, err := f.m.Client(f.opt.ProxyURL)
	if err != nil {
		return err
	}
	base := strings.TrimSuffix(f.m.Endpoints.CodexIssuer, "/")
	code, b, err := codexPost(f.ctx, c, base+"/api/accounts/deviceauth/usercode", map[string]string{"client_id": codexClientID})
	switch {
	case err != nil:
		return fmt.Errorf("couldn't reach ChatGPT for a sign-in code: %w", err)
	case code == http.StatusNotFound:
		return errors.New("ChatGPT doesn't take a device code for this sign-in now; use the browser sign-in")
	case code != http.StatusOK:
		return fmt.Errorf("ChatGPT gave no sign-in code (%d): %s", code, apiError(b, http.StatusText(code)))
	}
	var uc struct {
		ID       string `json:"device_auth_id"`
		Code     string `json:"user_code"`
		Code2    string `json:"usercode"`
		Interval any    `json:"interval"`
	}
	if err := json.Unmarshal(b, &uc); err != nil {
		return fmt.Errorf("ChatGPT's sign-in code didn't read: %w", err)
	}
	if uc.Code == "" {
		uc.Code = uc.Code2
	}
	if uc.ID == "" || uc.Code == "" {
		return errors.New("ChatGPT gave no sign-in code")
	}
	secs := 0
	switch v := uc.Interval.(type) {
	case string:
		secs, _ = strconv.Atoi(strings.TrimSpace(v))
	case float64:
		secs = int(v)
	}
	interval := time.Duration(secs) * time.Second
	if interval < pollFloor {
		interval = pollFloor
	}
	f.set(func(st *State) { st.URL, st.UserCode = base+"/codex/device", uc.Code })

	go func() {
		misses := 0
		for {
			select {
			case <-f.ctx.Done():
				return
			case <-time.After(interval):
			}
			code, b, err := codexPost(f.ctx, c, base+"/api/accounts/deviceauth/token",
				map[string]string{"device_auth_id": uc.ID, "user_code": uc.Code})
			switch {
			case f.ctx.Err() != nil:
				return
			case err != nil:
				if misses++; misses >= codexDevicePollMisses {
					f.finish(State{State: "failed", Error: "couldn't ask ChatGPT whether the code was entered: " + err.Error()})
					return
				}
				continue
			case code == http.StatusForbidden || code == http.StatusNotFound:
				misses = 0 // not entered yet
				continue
			case code != http.StatusOK:
				f.finish(State{State: "failed", Error: fmt.Sprintf("ChatGPT refused the sign-in (%d): %s", code, apiError(b, http.StatusText(code)))})
				return
			}
			var ok struct {
				Code     string `json:"authorization_code"`
				Verifier string `json:"code_verifier"`
			}
			if json.Unmarshal(b, &ok) != nil || ok.Code == "" || ok.Verifier == "" {
				f.finish(State{State: "failed", Error: "ChatGPT finished the sign-in but sent no code"})
				return
			}
			_ = f.finishWith(codexExchange(f.ctx, c, f.m.Endpoints.CodexToken, ok.Code, ok.Verifier, base+"/deviceauth/callback"))
			return
		}
	}()
	return nil
}

// pollFloor is the shortest wait between two polls of a device code.
var pollFloor = 5 * time.Second

// startCodexBrowser is ChatGPT's browser sign-in. ChatGPT sends the
// browser back only to localhost:1455, which a remote server can't take:
// the page the browser ends on carries the code, and that address pasted
// finishes the sign-in.
func startCodexBrowser(f *flow) error {
	c, err := f.m.Client(f.opt.ProxyURL)
	if err != nil {
		return err
	}
	f.redirect = codexRedirect
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", codexClientID)
	q.Set("redirect_uri", f.redirect)
	q.Set("scope", codexScopes)
	q.Set("code_challenge", pkceChallenge(f.verifier))
	q.Set("code_challenge_method", "S256")
	q.Set("id_token_add_organizations", "true")
	q.Set("codex_cli_simplified_flow", "true")
	q.Set("state", f.state)
	q.Set("originator", "codex_cli_rs")
	f.set(func(st *State) {
		st.URL = strings.TrimSuffix(f.m.Endpoints.CodexIssuer, "/") + "/oauth/authorize?" + q.Encode()
		st.Paste = "address"
	})
	f.submit = func(ctx context.Context, text string) error {
		code, err := pastedCode(text, f.redirect, f.state)
		if err != nil {
			return err
		}
		go func() {
			_ = f.finishWith(codexExchange(f.ctx, c, f.m.Endpoints.CodexToken, code, f.verifier, f.redirect))
		}()
		return nil
	}
	return nil
}

// codexExchange trades a code for tokens, as codex-rs does.
func codexExchange(ctx context.Context, c *http.Client, tokenURL, code, verifier, redirect string) (controlplane.SignedIn, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect},
		"client_id": {codexClientID}, "code_verifier": {verifier}}
	var tok struct {
		IDToken      string `json:"id_token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	h := http.Header{}
	codexHeaders(h)
	if err := postToken(ctx, c, tokenURL, "application/x-www-form-urlencoded", h, []byte(form.Encode()), &tok); err != nil {
		return controlplane.SignedIn{}, err
	}
	if tok.AccessToken == "" || tok.RefreshToken == "" || tok.IDToken == "" {
		return controlplane.SignedIn{}, errors.New("ChatGPT sent back no token")
	}
	return codexSignIn(tok.IDToken, tok.AccessToken, tok.RefreshToken, "", time.Now())
}

// codexSignIn is a ChatGPT sign-in as `codex login` writes auth.json.
func codexSignIn(idToken, accessToken, refreshToken, accountID string, refreshed time.Time) (controlplane.SignedIn, error) {
	id := jwtClaims(idToken)
	email := claimString(id, "email")
	if a := claimString(id, "https://api.openai.com/auth", "chatgpt_account_id"); a != "" {
		accountID = a
	}
	if email == "" || accountID == "" {
		return controlplane.SignedIn{}, errors.New("ChatGPT didn't say which account signed in")
	}
	auth, err := json.MarshalIndent(map[string]any{
		"OPENAI_API_KEY": nil,
		"auth_mode":      "chatgpt",
		"tokens": map[string]string{"id_token": idToken, "access_token": accessToken,
			"refresh_token": refreshToken, "account_id": accountID},
		"last_refresh": refreshed.UTC().Format(time.RFC3339Nano),
	}, "", "  ")
	if err != nil {
		return controlplane.SignedIn{}, err
	}
	return controlplane.SignedIn{
		Identity:    "chatgpt:" + accountID + ":" + strings.ToLower(email),
		Email:       email,
		Plan:        claimString(id, "https://api.openai.com/auth", "chatgpt_plan_type"),
		Credentials: map[string][]byte{CodexAuthFile: auth},
	}, nil
}

// codexAuth is auth.json's sign-in.
type codexAuth struct {
	AuthMode    string `json:"auth_mode"`
	APIKey      string `json:"OPENAI_API_KEY"`
	LastRefresh string `json:"last_refresh"`
	Tokens      struct {
		IDToken      string `json:"id_token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		AccountID    string `json:"account_id"`
	} `json:"tokens"`
}

// importCodex reads a pasted auth.json.
func importCodex(raw []byte) (controlplane.SignedIn, error) {
	var a codexAuth
	if err := json.Unmarshal(raw, &a); err != nil {
		return controlplane.SignedIn{}, errors.New("that isn't codex's auth.json")
	}
	if a.Tokens.RefreshToken == "" || a.Tokens.IDToken == "" {
		if a.APIKey != "" {
			return controlplane.SignedIn{}, errors.New("that auth.json holds an API key; use codex-apikey and enter the key")
		}
		return controlplane.SignedIn{}, errors.New("that auth.json holds no ChatGPT sign-in")
	}
	refreshed, _ := time.Parse(time.RFC3339Nano, a.LastRefresh)
	s, err := codexSignIn(a.Tokens.IDToken, a.Tokens.AccessToken, a.Tokens.RefreshToken, a.Tokens.AccountID, refreshed)
	if err != nil {
		return s, err
	}
	// kept as pasted: it may hold fields this version doesn't know
	s.Credentials[CodexAuthFile] = raw
	return s, nil
}

// codexRenewDue says when a stored codex sign-in is renewed before a
// session: its access token ends within an hour, or it was last refreshed
// over seven days ago (codex itself refreshes at eight), so the CLI in a
// session has no reason to refresh and spend the rotating refresh token
// beside another session on the same account.
func codexRenewDue(raw []byte, now time.Time) (bool, error) {
	var a codexAuth
	if err := json.Unmarshal(raw, &a); err != nil {
		return false, errors.New("the stored auth.json doesn't read")
	}
	if a.Tokens.RefreshToken == "" {
		return false, nil // an API key, or nothing to renew with
	}
	if exp, _ := jwtClaims(a.Tokens.AccessToken)["exp"].(float64); exp != 0 && time.Unix(int64(exp), 0).Before(now.Add(time.Hour)) {
		return true, nil
	}
	last, err := time.Parse(time.RFC3339Nano, a.LastRefresh)
	return err != nil || now.Sub(last) > 7*24*time.Hour, nil
}

// codexRenewable: an auth.json signed in to ChatGPT, not an API key.
func codexRenewable(raw []byte) bool {
	var a codexAuth
	return json.Unmarshal(raw, &a) == nil && a.Tokens.RefreshToken != ""
}

// renewCodex refreshes auth.json through ChatGPT's token endpoint, as
// codex-rs does, and answers the new file.
func renewCodex(ctx context.Context, c *http.Client, tokenURL string, raw []byte, reason string) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, errors.New("the stored auth.json doesn't read")
	}
	toks, _ := m["tokens"].(map[string]any)
	refresh, _ := toks["refresh_token"].(string)
	if refresh == "" {
		return nil, &controlplane.Refused{Msg: "the stored sign-in has no refresh token; sign in to it again"}
	}
	code, b, err := codexPost(ctx, c, tokenURL, map[string]string{"client_id": codexClientID,
		"grant_type": "refresh_token", "refresh_token": refresh, "refresh_reason": reason})
	if err != nil {
		return nil, fmt.Errorf("codex token refresh: %w", err)
	}
	var fresh struct {
		IDToken      string `json:"id_token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if code != http.StatusOK || json.Unmarshal(b, &fresh) != nil || fresh.AccessToken == "" {
		msg := apiError(b, http.StatusText(code))
		if code == http.StatusBadRequest || code == http.StatusUnauthorized || code == http.StatusForbidden {
			return nil, &controlplane.Refused{Msg: fmt.Sprintf("ChatGPT no longer takes this sign-in (%d): %s", code, msg)}
		}
		return nil, fmt.Errorf("codex token refresh (%d): %s", code, msg)
	}
	toks["access_token"] = fresh.AccessToken
	if fresh.IDToken != "" {
		toks["id_token"] = fresh.IDToken
	}
	if fresh.RefreshToken != "" {
		toks["refresh_token"] = fresh.RefreshToken
	}
	m["tokens"] = toks
	m["last_refresh"] = time.Now().UTC().Format(time.RFC3339Nano)
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	log.Printf("signin: codex sign-in renewed (%s)", reason)
	return out, nil
}
