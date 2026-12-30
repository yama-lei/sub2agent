package mcphub

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/crypto"
)

const (
	codeTTL           = 2 * time.Minute
	registerPerHour   = 20
	maxDocument       = 64 << 10
	maxDocuments      = 500
	maxRedirects      = 20
	maxRedirectLength = 2000
	scopes            = "agents machines"
)

func (h *Hub) resourceMetadata(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource": h.resource(), "authorization_servers": []string{h.PublicURL},
		"scopes_supported": strings.Fields(scopes), "bearer_methods_supported": []string{"header"},
		"resource_name": "sub2agent",
	})
}

func (h *Hub) serverMetadata(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         h.PublicURL,
		"authorization_endpoint":                         h.PublicURL + "/oauth/authorize",
		"token_endpoint":                                 h.PublicURL + "/oauth/token",
		"registration_endpoint":                          h.PublicURL + "/oauth/register",
		"revocation_endpoint":                            h.PublicURL + "/oauth/revoke",
		"scopes_supported":                               strings.Fields(scopes),
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"revocation_endpoint_auth_methods_supported":     []string{"none"},
		"code_challenge_methods_supported":               []string{"S256"},
		"client_id_metadata_document_supported":          true,
		"authorization_response_iss_parameter_supported": true,
	})
}

// client is who asks for access.
type client struct {
	ID, Name string
	// Host vouches for a client that is a document on the web; "" for a
	// registered one, whose name nobody checked.
	Host      string
	Redirects []string
}

func (h *Hub) clientByID(ctx context.Context, id string) (client, error) {
	if strings.HasPrefix(id, "https://") {
		return h.documentClient(ctx, id)
	}
	c, err := h.Store.MCPClientByID(ctx, id)
	if errors.Is(err, controlplane.ErrNotFound) {
		return client{}, problem("this server does not know the app any more; connect it again from the app")
	}
	if err != nil {
		return client{}, err
	}
	return client{ID: c.ID, Name: c.Name, Redirects: c.RedirectURIs}, nil
}

// problem is an error the user may read.
type problem string

func (p problem) Error() string { return string(p) }

type document struct {
	client  client
	expires time.Time
}

// documentClient reads a client from its metadata document, whose address
// is its ID.
func (h *Hub) documentClient(ctx context.Context, id string) (client, error) {
	u, err := url.Parse(id)
	if err != nil || len(id) > maxRedirectLength || u.Host == "" || u.User != nil || u.Fragment != "" || strings.Contains(id, "#") ||
		u.Path == "" || u.Path == "/" || slices.Contains(strings.Split(u.Path, "/"), "..") || slices.Contains(strings.Split(u.Path, "/"), ".") ||
		(u.Port() != "" && u.Port() != "443") {
		return client{}, problem("the app's address is not valid")
	}
	h.mu.Lock()
	d, ok := h.documents[id]
	h.mu.Unlock()
	if ok && time.Now().Before(d.expires) {
		return d.client, nil
	}
	cannot := func(why any) error {
		log.Printf("mcp: client metadata %s: %v", plain(id, 200), why)
		return problem(fmt.Sprintf("cannot read the app's details at %s", u.Host))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return client{}, cannot(err)
	}
	req.Header.Set("Accept", "application/json")
	res, err := h.fetch.Do(req)
	if err != nil {
		return client{}, cannot(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return client{}, cannot(res.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxDocument+1))
	if err != nil || len(raw) > maxDocument {
		return client{}, cannot("unreadable or too large")
	}
	var doc struct {
		ClientID     string   `json:"client_id"`
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return client{}, cannot(err)
	}
	if doc.ClientID != id {
		return client{}, cannot("its client_id is another")
	}
	if err := checkRedirects(doc.RedirectURIs); err != nil {
		return client{}, cannot(err)
	}
	c := client{ID: id, Name: clientName(doc.ClientName), Host: u.Host, Redirects: doc.RedirectURIs}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.documents) >= maxDocuments {
		clear(h.documents)
	}
	h.documents[id] = document{c, time.Now().Add(maxAge(res.Header.Get("Cache-Control")))}
	return c, nil
}

var maxAgePattern = regexp.MustCompile(`(?:^|[,\s])max-age=(\d{1,9})`)

func maxAge(cacheControl string) time.Duration {
	d := 5 * time.Minute
	if m := maxAgePattern.FindStringSubmatch(strings.ToLower(cacheControl)); m != nil {
		n, _ := strconv.Atoi(m[1])
		d = min(max(d, time.Duration(n)*time.Second), 24*time.Hour)
	}
	return d
}

func clientName(s string) string {
	if s = plain(s, 60); s == "" {
		return "Unnamed app"
	}
	return s
}

func checkRedirects(list []string) error {
	if len(list) == 0 || len(list) > maxRedirects {
		return fmt.Errorf("name 1 to %d redirect_uris", maxRedirects)
	}
	for _, raw := range list {
		u, err := url.Parse(raw)
		ok := err == nil && len(raw) <= maxRedirectLength && u.User == nil && !strings.Contains(raw, "#") && u.Opaque == ""
		if ok {
			switch u.Scheme {
			case "https":
				ok = u.Host != ""
			case "http":
				ok = loopback(u.Hostname())
			case "cursor":
			default:
				ok = false
			}
		}
		if !ok {
			return errors.New("a redirect_uri must be https, or http on this computer")
		}
	}
	return nil
}

// redirectAllowed: exact, but a program on the user's computer listens on
// whatever port is free (RFC 8252 §7.3).
func redirectAllowed(list []string, asked string) bool {
	if slices.Contains(list, asked) {
		return checkRedirects([]string{asked}) == nil
	}
	u, err := url.Parse(asked)
	if err != nil || u.Scheme != "http" || !loopback(u.Hostname()) || checkRedirects([]string{asked}) != nil {
		return false
	}
	for _, raw := range list {
		v, err := url.Parse(raw)
		if err == nil && v.Scheme == "http" && loopback(v.Hostname()) && v.Hostname() == u.Hostname() &&
			v.EscapedPath() == u.EscapedPath() && v.RawQuery == u.RawQuery {
			return true
		}
	}
	return false
}

func (h *Hub) register(w http.ResponseWriter, r *http.Request) {
	refuse := func(code int, kind, why string) {
		writeJSON(w, code, map[string]string{"error": kind, "error_description": why})
	}
	if !h.mayRegister(h.ClientAddr(r)) {
		refuse(http.StatusTooManyRequests, "temporarily_unavailable", "too many registrations; try again later")
		return
	}
	var in struct {
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxDocument)).Decode(&in); err != nil {
		refuse(http.StatusBadRequest, "invalid_client_metadata", "send a JSON object")
		return
	}
	if err := checkRedirects(in.RedirectURIs); err != nil {
		refuse(http.StatusBadRequest, "invalid_redirect_uri", err.Error())
		return
	}
	c, err := h.Store.RegisterMCPClient(r.Context(), clientName(in.ClientName), in.RedirectURIs)
	if errors.Is(err, controlplane.ErrMCPFull) {
		refuse(http.StatusServiceUnavailable, "temporarily_unavailable", "too many registrations; try again later")
		return
	}
	if err != nil {
		internal(w, "register", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id": c.ID, "client_id_issued_at": time.Now().Unix(), "client_name": c.Name, "redirect_uris": c.RedirectURIs,
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
		"token_endpoint_auth_method": "none", "scope": scopes,
	})
}

func (h *Hub) mayRegister(addr string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for a, times := range h.registrations {
		times = slices.DeleteFunc(times, func(t time.Time) bool { return now.Sub(t) > time.Hour })
		if len(times) == 0 {
			delete(h.registrations, a)
		} else {
			h.registrations[a] = times
		}
	}
	if len(h.registrations[addr]) >= registerPerHour {
		return false
	}
	h.registrations[addr] = append(h.registrations[addr], now)
	return true
}

// authRequest is a checked authorization request.
type authRequest struct {
	client    client
	redirect  *url.URL
	asked     string // the redirect address as sent
	state     string
	challenge string
	// refused goes back to the app: the client is sound, its request not.
	refused, why string
}

var challengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// readAuthRequest checks the query the app opened the consent page with. An
// error means that nothing may be sent to the redirect address.
func (h *Hub) readAuthRequest(ctx context.Context, rawQuery string) (*authRequest, error) {
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, problem("the link is not complete")
	}
	for _, vs := range q {
		if len(vs) > 1 {
			return nil, problem("the link repeats a parameter")
		}
	}
	c, err := h.clientByID(ctx, q.Get("client_id"))
	if err != nil {
		return nil, err
	}
	asked := q.Get("redirect_uri")
	if asked == "" && len(c.Redirects) == 1 {
		asked = c.Redirects[0]
	}
	if !redirectAllowed(c.Redirects, asked) {
		return nil, problem("the app asks to return to an address it did not register")
	}
	u, err := url.Parse(asked)
	if err != nil {
		return nil, problem("the app's return address is not valid")
	}
	a := &authRequest{client: c, redirect: u, asked: asked, state: q.Get("state"), challenge: q.Get("code_challenge")}
	switch {
	case q.Get("response_type") != "code":
		a.refused, a.why = "unsupported_response_type", "response_type must be code"
	case q.Get("code_challenge_method") != "S256" || !challengePattern.MatchString(a.challenge):
		a.refused, a.why = "invalid_request", "PKCE with S256 is required"
	case !h.ours(q.Get("resource")):
		a.refused, a.why = "invalid_target", "this server only gives access to "+h.resource()
	}
	return a, nil
}

// ours: a client may leave the resource out; this server has only one.
func (h *Hub) ours(resource string) bool {
	return resource == "" || strings.TrimSuffix(resource, "/") == h.resource()
}

// back is the app's address with the answer.
func (h *Hub) back(a *authRequest, answer url.Values) string {
	u := *a.redirect
	if a.state != "" {
		answer.Set("state", a.state)
	}
	answer.Set("iss", h.PublicURL)
	if u.RawQuery != "" {
		u.RawQuery += "&"
	}
	u.RawQuery += answer.Encode()
	return u.String()
}

type authCode struct {
	client    client
	redirect  string // as the app must repeat it
	challenge string
	userID    string
	access    controlplane.MCPAccess
	expires   time.Time
	used      bool
	twice     bool // used again, perhaps before grantID was known
	grantID   string
}

func (h *Hub) newCode(c *authCode) (string, error) {
	code, err := crypto.RandomHex(32)
	if err != nil {
		return "", err
	}
	now := time.Now()
	c.expires = now.Add(codeTTL)
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, v := range h.codes {
		// A used one stays a while, to notice its second use.
		if now.After(v.expires.Add(10 * time.Minute)) {
			delete(h.codes, k)
		}
	}
	h.codes[code] = c
	return code, nil
}

func (h *Hub) form(w http.ResponseWriter, r *http.Request) bool {
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	r.Body = http.MaxBytesReader(w, r.Body, maxDocument)
	if ct != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request", "error_description": "send a form"})
		return false
	}
	return true
}

func (h *Hub) token(w http.ResponseWriter, r *http.Request) {
	if !h.form(w, r) {
		return
	}
	f := r.PostForm
	refuse := func(kind, why string) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": kind, "error_description": why})
	}
	if !h.ours(f.Get("resource")) {
		refuse("invalid_target", "this server only gives access to "+h.resource())
		return
	}
	var t controlplane.MCPTokens
	var err error
	switch f.Get("grant_type") {
	case "authorization_code":
		t, err = h.redeem(r.Context(), f)
	case "refresh_token":
		t, err = h.Store.RefreshMCPTokens(r.Context(), f.Get("client_id"), f.Get("refresh_token"))
	default:
		refuse("unsupported_grant_type", "use authorization_code or refresh_token")
		return
	}
	if errors.Is(err, controlplane.ErrUnauthorized) {
		refuse("invalid_grant", "it has expired, was used before or was revoked; connect again")
		return
	}
	if err != nil {
		internal(w, "token", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"access_token": t.Access, "token_type": "Bearer",
		"expires_in": int(controlplane.MCPAccessTTL / time.Second), "refresh_token": t.Refresh, "scope": scopes})
}

// redeem trades a code for tokens. One try is all a code gets.
func (h *Hub) redeem(ctx context.Context, f url.Values) (controlplane.MCPTokens, error) {
	none := controlplane.MCPTokens{}
	h.mu.Lock()
	c := h.codes[f.Get("code")]
	if c == nil {
		h.mu.Unlock()
		return none, controlplane.ErrUnauthorized
	}
	if c.used {
		c.twice = true
		userID, grantID := c.userID, c.grantID
		h.mu.Unlock()
		// Two parties hold this code: neither keeps access.
		if grantID != "" {
			if err := h.endGrant(ctx, userID, grantID); err != nil && !errors.Is(err, controlplane.ErrNotFound) {
				return none, err
			}
		}
		return none, controlplane.ErrUnauthorized
	}
	c.used = true
	h.mu.Unlock()

	sum := sha256.Sum256([]byte(f.Get("code_verifier")))
	proof := base64.RawURLEncoding.EncodeToString(sum[:])
	redirect := f.Get("redirect_uri")
	if time.Now().After(c.expires) || f.Get("client_id") != c.client.ID || (redirect != "" && redirect != c.redirect) ||
		subtle.ConstantTimeCompare([]byte(proof), []byte(c.challenge)) != 1 {
		return none, controlplane.ErrUnauthorized
	}
	if _, err := h.Store.PrincipalFor(ctx, c.userID); err != nil {
		return none, err
	}
	id, t, err := h.Store.CreateMCPGrant(ctx, controlplane.MCPGrant{UserID: c.userID, ClientID: c.client.ID, ClientName: c.client.Name, Access: c.access})
	if err != nil {
		return none, err
	}
	h.mu.Lock()
	c.grantID = id
	twice := c.twice
	h.mu.Unlock()
	if twice {
		_ = h.endGrant(ctx, c.userID, id)
		return none, controlplane.ErrUnauthorized
	}
	log.Printf("mcp: user %s connected %q (%s)", c.userID, c.client.Name, id)
	return t, nil
}

// revoke ends the whole grant of either token. It never says whether there
// was one.
func (h *Hub) revoke(w http.ResponseWriter, r *http.Request) {
	if !h.form(w, r) {
		return
	}
	userID, grantID, err := h.Store.MCPGrantOfToken(r.Context(), r.PostForm.Get("token"))
	if err == nil {
		err = h.endGrant(r.Context(), userID, grantID)
	}
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		internal(w, "revoke", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}
