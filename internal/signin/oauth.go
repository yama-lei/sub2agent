package signin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// tokenRefused is a token endpoint turning a request away.
type tokenRefused struct {
	status int
	msg    string
}

func (e *tokenRefused) Error() string {
	return fmt.Sprintf("the sign-in was refused (%d): %s", e.status, e.msg)
}

// postToken posts body to a token endpoint and decodes its JSON answer
// into out; a status other than 200 is a *tokenRefused.
func postToken(ctx context.Context, c *http.Client, tokenURL, ctype string, h http.Header, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	for k, v := range h {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return &tokenRefused{resp.StatusCode, apiError(b, http.StatusText(resp.StatusCode))}
	}
	return json.Unmarshal(b, out)
}

// apiError is the message an OAuth or API error body carries.
func apiError(b []byte, fallback string) string {
	var e struct {
		Error            any    `json:"error"`
		ErrorDescription string `json:"error_description"`
		Detail           string `json:"detail"`
		Message          string `json:"message"`
	}
	_ = json.Unmarshal(b, &e)
	for _, m := range []string{e.ErrorDescription, e.Detail, e.Message} {
		if m != "" {
			return m
		}
	}
	switch v := e.Error.(type) {
	case string:
		if v != "" {
			return v
		}
	case map[string]any:
		if m, _ := v["message"].(string); m != "" {
			return m
		}
	}
	return fallback
}

// jwtClaims are a JWT's claims, unverified: only read for names the token
// endpoint itself handed back.
func jwtClaims(tok string) map[string]any {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

func claimString(m map[string]any, keys ...string) string {
	var v any = m
	for _, k := range keys {
		mm, ok := v.(map[string]any)
		if !ok {
			return ""
		}
		v = mm[k]
	}
	s, _ := v.(string)
	return s
}

// pastedCode reads an authorization code from what a browser that could
// not reach redirect ended on: the whole address (checked against
// redirect and state), or its query alone.
func pastedCode(raw, redirect, state string) (string, error) {
	raw = strings.TrimSpace(raw)
	want, err := url.Parse(redirect)
	if err != nil {
		return "", err
	}
	var q url.Values
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" {
		if !strings.EqualFold(u.Hostname(), want.Hostname()) || u.Port() != want.Port() || u.Path != want.Path {
			return "", errors.New("that address isn't from this sign-in: paste the one the browser ended on")
		}
		q = u.Query()
	} else if qs, err := url.ParseQuery(strings.TrimPrefix(raw, "?")); err == nil && qs.Get("code") != "" {
		q = qs
	} else {
		return "", errors.New("paste the whole address the browser ended on (it starts with " + want.Scheme + "://" + want.Host + ")")
	}
	if e := q.Get("error"); e != "" {
		msg := q.Get("error_description")
		if msg == "" {
			msg = e
		}
		return "", errors.New("the sign-in was refused: " + msg)
	}
	if q.Get("state") != state {
		return "", errors.New("that address is from another sign-in: start again and paste the address of this one")
	}
	code := q.Get("code")
	if code == "" {
		return "", errors.New("the address carries no sign-in code")
	}
	return code, nil
}
