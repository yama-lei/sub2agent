package signin

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/netproxy"
	"github.com/yama-lei/sub2agent/internal/sandbox"
)

// googleApp is a Google OAuth client an agent signs in under.
type googleApp struct {
	clientID string
}

// antigravityApp is the OAuth client agy (Antigravity CLI) signs in under.
var antigravityApp = googleApp{
	clientID: "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com",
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

var (
	agyURLs     = regexp.MustCompile(`https://accounts\.google\.com/o/oauth2?(?:/v2)?/auth\?[^\s"'<>]+`)
	agyLinkWait = 30 * time.Second
)

// startGoogle runs Antigravity's own `agy acp --login` in a scratch HOME
// through the account's proxy: the sign-in link, token exchange and saved
// token file are all agy's, so the server needs no OAuth client secret.
// The authorization code (or full callback URL) is handed back on stdin.
func startGoogle(f *flow) error {
	bin := f.m.AgyBin
	if bin == "" {
		bin = "agy"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return errors.New("the server has no Antigravity CLI (`agy`) to sign in with; install it, or use Import")
	}
	root := f.m.ScratchDir
	if root != "" {
		if err := os.MkdirAll(root, 0o700); err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp(root, "agy-signin-")
	if err != nil {
		return err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	upstream := f.opt.ProxyURL
	if upstream == "" {
		upstream = f.m.DefaultProxy
	}
	egress, err := netproxy.StartEgress(filepath.Join(dir, "egress.sock"), upstream, f.m.AllowPrivate)
	if err != nil {
		cleanup()
		return err
	}
	proxyURL, err := egress.ListenTCP()
	if err != nil {
		egress.Close()
		cleanup()
		return err
	}
	opened := filepath.Join(dir, ".opened-url")
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir,
		"LANG=C.UTF-8", "TERM=dumb", "NO_COLOR=1",
		"HTTPS_PROXY=" + proxyURL, "HTTP_PROXY=" + proxyURL,
		"https_proxy=" + proxyURL, "http_proxy=" + proxyURL,
	}
	if f.m.Browser != "" {
		env = append(env, "BROWSER="+f.m.Browser, OpenedURLEnv+"="+opened)
	}
	cmd := exec.CommandContext(f.ctx, path, "acp", "--login")
	cmd.Dir = dir
	cmd.Env = env
	in, err := cmd.StdinPipe()
	if err != nil {
		egress.Close()
		cleanup()
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = in.Close()
		egress.Close()
		cleanup()
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		_ = in.Close()
		egress.Close()
		cleanup()
		return err
	}
	stopAll := func() { _ = in.Close(); egress.Close(); cleanup() }

	var said struct {
		sync.Mutex
		last string
	}
	printed := make(chan string, 1)
	exited := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			line := strings.TrimSpace(ansiRE.ReplaceAllString(sc.Text(), ""))
			if u := agyURLs.FindString(line); u != "" {
				select {
				case printed <- u:
				default:
				}
				continue
			}
			if line != "" {
				said.Lock()
				said.last = line
				said.Unlock()
			}
		}
		werr := cmd.Wait()
		said.Lock()
		msg := said.last
		said.Unlock()
		if msg == "" {
			msg = "agy acp --login didn't finish"
		}
		if werr == nil && f.ctx.Err() == nil {
			s, err := agySignedIn(dir)
			_ = f.finishWith(s, err)
		} else {
			f.finish(State{State: "failed", Error: msg})
		}
		stopAll()
		exited <- msg
	}()

	// Prefer a URL handed to BROWSER when one arrives, falling back to the
	// printed link promptly since agy prints the full Google OAuth URL.
	var link, printedLink string
	deadline := time.After(agyLinkWait)
	var grace <-chan time.Time
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for link == "" {
		if f.m.Browser != "" {
			if b, err := os.ReadFile(opened); err == nil && len(b) > 0 {
				link = strings.TrimSpace(string(b))
				break
			}
		}
		select {
		case u := <-printed:
			if printedLink == "" {
				printedLink = u
				if f.m.Browser == "" {
					link = printedLink
				} else {
					grace = time.After(500 * time.Millisecond)
				}
			}
		case msg := <-exited:
			return errors.New(msg)
		case <-grace:
			link = printedLink
		case <-deadline:
			if link = printedLink; link == "" {
				f.stop()
				return errors.New("agy acp --login gave no sign-in link; is this agy too old for acp --login?")
			}
		case <-tick.C:
		}
	}
	f.set(func(st *State) { st.URL, st.Paste = link, "code-or-address" })
	f.submit = func(ctx context.Context, text string) error {
		if strings.ContainsAny(text, "\r\n") {
			return errors.New("paste a single authorization code or callback URL")
		}
		if _, err := io.WriteString(in, text+"\n"); err != nil {
			return errors.New("the sign-in is over; start it again")
		}
		return nil
	}
	return nil
}

// agySignedIn reads what `agy acp --login` left in home.
func agySignedIn(home string) (controlplane.SignedIn, error) {
	raw, err := os.ReadFile(filepath.Join(home, AgyTokenFile))
	if err != nil {
		return controlplane.SignedIn{}, errors.New("Antigravity signed in, but kept no sign-in the server can read (is it set to use a keyring?)")
	}
	return importAgy(raw)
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
