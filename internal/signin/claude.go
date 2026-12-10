package signin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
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

// OpenedURLEnv names the file sub2agentd, run as the BROWSER of a
// `claude auth login` it started, writes the page it was asked to open to.
const OpenedURLEnv = "SUB2AGENT_OPENED_URL"

// TookOpenedURL is sub2agentd run as that browser: it writes the page
// down and does nothing else. args are the command's arguments.
func TookOpenedURL(args []string) bool {
	f := os.Getenv(OpenedURLEnv)
	if f == "" || len(args) != 1 || !strings.HasPrefix(args[0], "https://") {
		return false
	}
	_ = os.WriteFile(f, []byte(args[0]), 0o600)
	return true
}

var (
	ansiRE     = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07]*\x07`)
	claudeURLs = regexp.MustCompile(`https://[^\s"'<>]+/oauth/authorize\?[^\s"'<>]+`)
)

// claudeLinkWait is how long `claude auth login` has to give its link.
var claudeLinkWait = 30 * time.Second

// startClaudeCLI runs Claude Code's own `claude auth login --claudeai`
// in a scratch config dir, through the account's proxy: the sign-in page,
// the tokens and who signed in are all Claude Code's, and the server asks
// Anthropic nothing itself. The code Claude's page shows (or the address
// a browser ended on) is handed to the waiting CLI.
func startClaudeCLI(f *flow) error {
	bin := f.m.ClaudeBin
	if bin == "" {
		bin = "claude"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return errors.New("the server has no Claude Code (`claude`) to sign in with; install it, or use a setup-token")
	}
	root := f.m.ScratchDir
	if root != "" {
		if err := os.MkdirAll(root, 0o700); err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp(root, "claude-signin-")
	if err != nil {
		return err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	cfgDir := filepath.Join(dir, ".claude")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		cleanup()
		return err
	}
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
	stopAll := func() { egress.Close(); cleanup() }

	opened := filepath.Join(dir, ".opened-url")
	cmd := exec.CommandContext(f.ctx, path, "auth", "login", "--claudeai")
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "CLAUDE_CONFIG_DIR=" + cfgDir,
		"LANG=C.UTF-8", "TERM=dumb", "NO_COLOR=1",
		"HTTPS_PROXY=" + proxyURL, "HTTP_PROXY=" + proxyURL, "https_proxy=" + proxyURL, "http_proxy=" + proxyURL,
		"BROWSER=" + f.m.Browser, OpenedURLEnv + "=" + opened,
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		stopAll()
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		stopAll()
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		stopAll()
		return err
	}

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
			if u := claudeURLs.FindString(line); u != "" {
				select {
				case printed <- u:
				default:
				}
				continue
			}
			line = strings.TrimSpace(strings.TrimPrefix(line, "Paste code here if prompted >"))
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
			msg = "claude auth login didn't finish"
		}
		if werr == nil && f.ctx.Err() == nil {
			s, err := claudeSignedIn(cfgDir, dir)
			_ = f.finishWith(s, err)
		} else {
			f.finish(State{State: "failed", Error: msg})
		}
		stopAll()
		exited <- msg
	}()

	// The page Claude Code hands its browser is the whole sign-in link;
	// the one it prints is a short form, so it is used only when no
	// browser was asked to open anything.
	var link, openedLink, printedLink string
	deadline := time.After(claudeLinkWait)
	var grace <-chan time.Time
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for link == "" {
		if b, err := os.ReadFile(opened); err == nil && len(b) > 0 {
			openedLink = strings.TrimSpace(string(b))
			link = openedLink
			break
		}
		select {
		case u := <-printed:
			if printedLink == "" {
				printedLink = u
				grace = time.After(5 * time.Second) // the browser, if any, is being started
			}
		case msg := <-exited:
			return errors.New(msg)
		case <-grace:
			link = printedLink
		case <-deadline:
			if link = printedLink; link == "" {
				f.stop()
				return errors.New("claude auth login gave no sign-in link; is this Claude Code too old for --claudeai?")
			}
		case <-tick.C:
		}
	}
	callbackPort := ""
	if u, err := url.Parse(openedLink); err == nil {
		if r, err := url.Parse(u.Query().Get("redirect_uri")); err == nil && isLoopback(r.Hostname()) {
			callbackPort = r.Port()
		}
	}
	paste := "code"
	if callbackPort != "" {
		paste = "code-or-address"
	}
	f.set(func(st *State) { st.URL, st.Paste = link, paste })
	f.submit = func(ctx context.Context, text string) error {
		if u, err := url.Parse(text); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
			if callbackPort == "" || u.Port() != callbackPort || !isLoopback(u.Hostname()) || u.Query().Get("code") == "" {
				return errors.New("that address isn't from this sign-in: paste the code Claude's page shows")
			}
			rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(rctx, http.MethodGet, "http://127.0.0.1:"+callbackPort+u.RequestURI(), nil)
			if err != nil {
				return err
			}
			c := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			res, err := c.Do(req)
			if err != nil {
				return errors.New("Claude Code didn't take that address: " + err.Error())
			}
			res.Body.Close()
			return nil
		}
		if code, state, ok := strings.Cut(text, "#"); ok && code != "" && state != "" && !strings.ContainsAny(text, " \t\r\n") {
			if _, err := io.WriteString(in, text+"\n"); err != nil {
				return errors.New("the sign-in is over; start it again")
			}
			return nil
		}
		return errors.New("paste the code Claude's page shows (it has a # in it)")
	}
	return nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// claudeSignedIn reads what `claude auth login` left in cfgDir.
func claudeSignedIn(cfgDir, home string) (controlplane.SignedIn, error) {
	creds, err := os.ReadFile(filepath.Join(cfgDir, ".credentials.json"))
	if err != nil {
		return controlplane.SignedIn{}, errors.New("Claude Code signed in, but kept no sign-in the server can read (is it set to use a keychain?)")
	}
	s, err := importClaudeCredentials(creds)
	if err != nil {
		return s, err
	}
	var profile struct {
		OAuthAccount map[string]any `json:"oauthAccount"`
	}
	for _, p := range []string{filepath.Join(cfgDir, ".claude.json"), filepath.Join(home, ".claude.json")} {
		if b, err := os.ReadFile(p); err == nil && json.Unmarshal(b, &profile) == nil && profile.OAuthAccount != nil {
			break
		}
	}
	if acct := profile.OAuthAccount; acct != nil {
		email, _ := acct["emailAddress"].(string)
		uuid, _ := acct["accountUuid"].(string)
		org, _ := acct["organizationUuid"].(string)
		if uuid != "" {
			s.Identity = "claude:" + uuid + ":" + org
		}
		s.Email = email
		if b, err := json.Marshal(acct); err == nil {
			s.Credentials[sandbox.ClaudeAccountFile] = b
		}
	}
	return s, nil
}

// importClaudeCredentials reads Claude Code's .credentials.json. With no
// profile to name the account, it is known by its refresh token.
func importClaudeCredentials(raw []byte) (controlplane.SignedIn, error) {
	var c struct {
		OAuth struct {
			AccessToken      string `json:"accessToken"`
			RefreshToken     string `json:"refreshToken"`
			SubscriptionType string `json:"subscriptionType"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(raw, &c); err != nil || c.OAuth.AccessToken == "" {
		return controlplane.SignedIn{}, errors.New("that isn't Claude Code's .credentials.json (no claudeAiOauth sign-in)")
	}
	key := c.OAuth.RefreshToken
	if key == "" {
		key = c.OAuth.AccessToken
	}
	return controlplane.SignedIn{
		Identity:    "claude-token:" + shortHash(key),
		Plan:        c.OAuth.SubscriptionType,
		Credentials: map[string][]byte{sandbox.ClaudeCredentialsFile: raw},
	}, nil
}

var setupTokenRE = regexp.MustCompile(`^sk-ant-oat01-[A-Za-z0-9_-]{20,}$`)

// setupTokenSignIn is a `claude setup-token` token: a long-lived token
// with inference scope only, handed to Claude Code as
// CLAUDE_CODE_OAUTH_TOKEN. It doesn't rotate, so it is the safest way to
// pool a Claude account; it says nothing of whose account it is, so it is
// known by a hash of itself.
func setupTokenSignIn(text string) (controlplane.SignedIn, error) {
	tok := strings.TrimSpace(text)
	if !setupTokenRE.MatchString(tok) {
		return controlplane.SignedIn{}, errors.New("that isn't a Claude setup-token (run `claude setup-token`; it starts with sk-ant-oat01-)")
	}
	return controlplane.SignedIn{
		Identity: "setup-token:" + shortHash(tok),
		Env:      map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": tok},
	}, nil
}

// importSignIn reads a pasted credential file for agent.
func importSignIn(agent, text string) (controlplane.SignedIn, error) {
	raw := []byte(strings.TrimSpace(text))
	if len(raw) == 0 {
		return controlplane.SignedIn{}, errors.New("paste the credential file's contents")
	}
	if len(raw) > sandbox.MaxCredentialBytes {
		return controlplane.SignedIn{}, errors.New("that is too large to be a credential file")
	}
	switch agent {
	case "codex":
		return importCodex(raw)
	case "agy":
		return importAgy(raw)
	case "claude":
		if setupTokenRE.Match(raw) {
			return setupTokenSignIn(string(raw))
		}
		return importClaudeCredentials(raw)
	}
	return controlplane.SignedIn{}, errors.New("sub2agent can't import a sign-in for " + agent)
}
