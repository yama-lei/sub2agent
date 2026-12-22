package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// DeviceCode is a started OAuth device flow. Interval and ExpiresIn are seconds.
type DeviceCode struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	Interval        int    `json:"interval"`
	ExpiresIn       int    `json:"expires_in"`
}

var (
	// ErrDevicePending means the user has not yet approved the device code.
	ErrDevicePending = errors.New("github: authorization pending")
	// ErrDeviceSlowDown means the caller must poll less often.
	ErrDeviceSlowDown = errors.New("github: polling too fast")
)

// deviceScope lets a workspace clone, push and open pull requests. GitHub Apps
// ignore it and use their configured permissions.
const deviceScope = "repo read:user user:email"

// DeviceStart begins the OAuth device flow.
func (c *Client) DeviceStart(ctx context.Context, clientID string) (DeviceCode, error) {
	var out struct {
		DeviceCode
		oauthError
	}
	if err := c.oauth(ctx, "/login/device/code", url.Values{"client_id": {clientID}, "scope": {deviceScope}}, &out); err != nil {
		return DeviceCode{}, err
	}
	if out.Code != "" {
		return DeviceCode{}, out.err()
	}
	if out.DeviceCode.DeviceCode == "" || out.UserCode == "" {
		return DeviceCode{}, errors.New("github: incomplete device code response")
	}
	return out.DeviceCode, nil
}

// DevicePoll asks once whether the user approved; see ErrDevicePending and
// ErrDeviceSlowDown.
func (c *Client) DevicePoll(ctx context.Context, clientID, deviceCode string) (string, error) {
	var out struct {
		AccessToken string `json:"access_token"`
		oauthError
	}
	err := c.oauth(ctx, "/login/oauth/access_token", url.Values{
		"client_id":   {clientID},
		"device_code": {deviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}, &out)
	if err != nil {
		return "", err
	}
	switch out.Code {
	case "":
		if out.AccessToken == "" {
			return "", errors.New("github: no access token in response")
		}
		return out.AccessToken, nil
	case "authorization_pending":
		return "", ErrDevicePending
	case "slow_down":
		return "", ErrDeviceSlowDown
	}
	return "", out.err()
}

type oauthError struct {
	Code        string `json:"error"`
	Description string `json:"error_description"`
}

func (e oauthError) err() error {
	msg := e.Code
	if e.Description != "" {
		msg += ": " + e.Description
	}
	return &Error{Status: http.StatusBadRequest, Message: msg}
}

func (c *Client) oauth(ctx context.Context, path string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.webBase()+path, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	res, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("github: %w", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("github: read response: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return apiError(res.StatusCode, data, "")
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("github: decode response: %w", err)
	}
	return nil
}
