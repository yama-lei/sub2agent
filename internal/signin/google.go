package signin

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"crypto/rand"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/sandbox"
)

// googleApp is a Google OAuth client an agent signs in under.
type googleApp struct {
	clientID, clientSecret string
	scopes                 []string
	callback               string
}

// antigravityApp is the OAuth client agy (Antigravity CLI) signs in under.
var antigravityApp = googleApp{
	clientID: "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com",
	scopes: []string{"https://www.googleapis.com/auth/cloud-platform",
		"https://www.googleapis.com/auth/userinfo.email", "https://www.googleapis.com/auth/userinfo.profile",
		"https://www.googleapis.com/auth/cclog", "https://www.googleapis.com/auth/experimentsandconfigs"},
	callback: "/oauth-callback",
}

// AgyTokenFile is where agy keeps its sign-in in the sandbox.
const AgyTokenFile = sandbox.AgyTokenFile

const antigravityClientSecretEnv = "SUB2AGENTD_ANTIGRAVITY_CLIENT_SECRET"

func antigravityClientSecret() (string, error) {
	secret := strings.TrimSpace(os.Getenv(antigravityClientSecretEnv))
	if secret == "" {
		return "", fmt.Errorf("Antigravity Google OAuth requires %s on the server", antigravityClientSecretEnv)
	}
	return secret, nil
}

// startGoogle begins Antigravity's Google sign-in. Google sends the browser to
// a loopback port the server doesn't have; the address the browser ends
// on, pasted, finishes it.
func startGoogle(f *flow) error {
	app := antigravityApp
	secret, err := antigravityClientSecret()
	if err != nil {
		return err
	}
	app.clientSecret = secret
	c, err := f.m.Client(f.opt.ProxyURL)
	if err != nil {
		return err
	}
	port, err := rand.Int(rand.Reader, big.NewInt(20000))
	if err != nil {
		return err
	}
	f.redirect = fmt.Sprintf("http://localhost:%d%s", 40000+port.Int64(), app.callback)
	q := url.Values{}
	q.Set("client_id", app.clientID)
	q.Set("redirect_uri", f.redirect)
	q.Set("response_type", "code")
	q.Set("scope", strings.Join(app.scopes, " "))
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	q.Set("state", f.state)
	q.Set("code_challenge", pkceChallenge(f.verifier))
	q.Set("code_challenge_method", "S256")
	f.set(func(st *State) {
		st.URL = f.m.Endpoints.GoogleAuthorize + "?" + q.Encode()
		st.Paste = "address"
	})
	f.submit = func(ctx context.Context, text string) error {
		code, err := pastedCode(text, f.redirect, f.state)
		if err != nil {
			return err
		}
		go func() { _ = f.finishWith(googleExchange(f.ctx, c, f.m.Endpoints, app, code, f.verifier, f.redirect)) }()
		return nil
	}
	return nil
}

// googleExchange trades the code for tokens and finds whose account it is.
func googleExchange(ctx context.Context, c *http.Client, ep Endpoints, app googleApp, code, verifier, redirect string) (controlplane.SignedIn, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect},
		"client_id": {app.clientID}, "client_secret": {app.clientSecret}, "code_verifier": {verifier}}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		TokenType    string `json:"token_type"`
		IDToken      string `json:"id_token"`
	}
	if err := postToken(ctx, c, ep.GoogleToken, "application/x-www-form-urlencoded", nil, []byte(form.Encode()), &tok); err != nil {
		return controlplane.SignedIn{}, err
	}
	if tok.AccessToken == "" || tok.RefreshToken == "" {
		return controlplane.SignedIn{}, errors.New("Google sent back no token")
	}
	email, err := googleWho(ctx, c, ep.GoogleUserInfo, tok.AccessToken)
	if err != nil {
		return controlplane.SignedIn{}, err
	}
	if tok.TokenType == "" {
		tok.TokenType = "Bearer"
	}
	stored := map[string]any{
		"token": map[string]any{
			"access_token":  tok.AccessToken,
			"token_type":    tok.TokenType,
			"refresh_token": tok.RefreshToken,
			"expiry":        time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Format(time.RFC3339Nano),
			"expires_in":    tok.ExpiresIn,
		},
		"auth_method":    "consumer",
		"id_token_email": email,
	}
	if tok.IDToken != "" {
		stored["id_token"] = tok.IDToken
	}
	b, err := json.Marshal(stored)
	if err != nil {
		return controlplane.SignedIn{}, err
	}
	return controlplane.SignedIn{Identity: "google:" + strings.ToLower(email), Email: email,
		Credentials: map[string][]byte{AgyTokenFile: b}}, nil
}

// googleWho is whose Google account an access token is.
func googleWho(ctx context.Context, c *http.Client, userInfo, access string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, userInfo, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	res, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var who struct {
		Email string `json:"email"`
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK || json.Unmarshal(b, &who) != nil || who.Email == "" {
		return "", errors.New("Google didn't say whose account this is")
	}
	return who.Email, nil
}

// agyStored is agy's sign-in, decoded.
type agyStored struct {
	Token   map[string]any `json:"token"`
	Email   string         `json:"id_token_email"`
	IDToken string         `json:"id_token"`
}

// agyDecode is a value as go-keyring stored it: agy's JSON, behind a
// "go-keyring-base64:" or "go-keyring-encoded:" (hex) prefix or as is.
func agyDecode(raw string) string {
	v := strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(v, "go-keyring-base64:"):
		if b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(v, "go-keyring-base64:")); err == nil {
			return string(b)
		}
	case strings.HasPrefix(v, "go-keyring-encoded:"):
		if b, err := hex.DecodeString(strings.TrimPrefix(v, "go-keyring-encoded:")); err == nil {
			return string(b)
		}
	}
	return v
}

// importAgy reads a pasted agy sign-in: antigravity-oauth-token, or the
// keyring's value (`secret-tool lookup service gemini username
// antigravity` on Linux, the keychain's on macOS).
func importAgy(raw []byte) (controlplane.SignedIn, error) {
	v := agyDecode(string(raw))
	var s agyStored
	if err := json.Unmarshal([]byte(v), &s); err != nil || s.Token == nil {
		return controlplane.SignedIn{}, errors.New("that isn't agy's sign-in (antigravity-oauth-token, or the keyring's \"gemini\"/\"antigravity\" item)")
	}
	if s.Email == "" {
		s.Email = claimString(jwtClaims(s.IDToken), "email")
	}
	if r, _ := s.Token["refresh_token"].(string); r == "" {
		return controlplane.SignedIn{}, errors.New("that agy sign-in has no refresh token")
	}
	if s.Email == "" {
		return controlplane.SignedIn{}, errors.New("that agy sign-in doesn't say whose account it is")
	}
	return controlplane.SignedIn{Identity: "google:" + strings.ToLower(s.Email), Email: s.Email,
		Credentials: map[string][]byte{AgyTokenFile: []byte(v)}}, nil
}

// agyRenewDue: renewed before a session when its access token has under
// ten minutes left. Google's refresh token doesn't rotate, so agy
// refreshing it in a session is harmless; this saves the session the wait.
func agyRenewDue(raw []byte, now time.Time) (bool, error) {
	var s agyStored
	if err := json.Unmarshal(raw, &s); err != nil || s.Token == nil {
		return false, errors.New("the stored agy sign-in doesn't read")
	}
	v, _ := s.Token["expiry"].(string)
	t, err := time.Parse(time.RFC3339Nano, v)
	return err != nil || t.Before(now.Add(10*time.Minute)), nil
}

// renewAgy has Google renew the access token with the sign-in's refresh
// token, as agy does, and answers the new file.
func renewAgy(ctx context.Context, c *http.Client, tokenURL string, raw []byte) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, errors.New("the stored agy sign-in doesn't read")
	}
	tok, _ := m["token"].(map[string]any)
	refresh, _ := tok["refresh_token"].(string)
	if refresh == "" {
		return nil, &controlplane.Refused{Msg: "the stored agy sign-in has no refresh token; sign in to it again"}
	}
	secret, err := antigravityClientSecret()
	if err != nil {
		return nil, err
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh},
		"client_id": {antigravityApp.clientID}, "client_secret": {secret}}
	var fresh struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		TokenType   string `json:"token_type"`
	}
	err = postToken(ctx, c, tokenURL, "application/x-www-form-urlencoded", nil, []byte(form.Encode()), &fresh)
	var refused *tokenRefused
	switch {
	case errors.As(err, &refused) && refused.status >= 400 && refused.status < 500:
		return nil, &controlplane.Refused{Msg: fmt.Sprintf("Google no longer takes this sign-in (%s)", refused.msg)}
	case err != nil:
		return nil, fmt.Errorf("agy token refresh: %w", err)
	case fresh.AccessToken == "":
		return nil, errors.New("agy token refresh: Google sent back no token")
	}
	tok["access_token"] = fresh.AccessToken
	if fresh.TokenType != "" {
		tok["token_type"] = fresh.TokenType
	}
	if fresh.ExpiresIn > 0 {
		tok["expires_in"] = fresh.ExpiresIn
		tok["expiry"] = time.Now().Add(time.Duration(fresh.ExpiresIn) * time.Second).Format(time.RFC3339Nano)
	}
	m["token"] = tok
	return json.Marshal(m)
}
