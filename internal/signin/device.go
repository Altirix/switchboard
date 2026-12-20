package signin

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// This file is the device authorization grant (RFC 8628). The client shows the user a code and an address. The
// user opens the address on any device with a browser, and signs in there. The client asks the token endpoint until
// the sign-in is done.

// DevicePrompt is what the user must do to sign in.
type DevicePrompt struct {
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	// VerificationURIComplete holds the code already, when the provider gives it.
	VerificationURIComplete string `json:"verification_uri_complete,omitempty"`
}

// deviceAnswer is the device authorization endpoint's answer.
type deviceAnswer struct {
	DevicePrompt
	DeviceCode string `json:"device_code"`
	ExpiresIn  int64  `json:"expires_in"`
	Interval   int64  `json:"interval"`
	Error      string `json:"error"`
}

// The default poll interval, and how much slow_down adds (RFC 8628, sections 3.2 and 3.5).
const (
	defaultInterval = 5 * time.Second
	slowDownStep    = 5 * time.Second
)

// Device signs in with the device authorization grant. It calls show once with what the user must do, then waits
// for the sign-in, until the code ends or ctx ends.
func (c *Client) Device(ctx context.Context, show func(DevicePrompt)) (Token, error) {
	if c.Provider.DeviceEndpoint == "" {
		return Token{}, fmt.Errorf("%w: the provider has no device authorization grant", ErrSignIn)
	}
	d, err := c.authorize(ctx)
	if err != nil {
		return Token{}, err
	}
	show(d.DevicePrompt)
	interval := max(time.Duration(d.Interval)*time.Second, defaultInterval)
	deadline := c.Now().Add(time.Duration(d.ExpiresIn) * time.Second)
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {d.DeviceCode}}
	pause := c.Wait
	if pause == nil {
		pause = wait
	}
	for {
		if err := pause(ctx, interval); err != nil {
			return Token{}, err
		}
		if d.ExpiresIn > 0 && c.Now().After(deadline) {
			return Token{}, fmt.Errorf("%w: the code ended before the sign-in", ErrSignIn)
		}
		a, status, err := c.postToken(ctx, form)
		if err != nil {
			return Token{}, err
		}
		switch a.Error {
		case "authorization_pending":
			continue
		case "slow_down":
			interval += slowDownStep
			continue
		case "":
			if status == http.StatusOK && a.AccessToken != "" {
				return c.token(a), nil
			}
		}
		return Token{}, fmt.Errorf("%w: %s", ErrSignIn, describe(a, status))
	}
}

// wait waits for d, or for ctx to end.
func wait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// safeURL reports whether an address of the provider is https, or http on a loopback host, with no control character.
func safeURL(u string) bool { return checkURL(u) == nil && printable(u) == u }

// authorize asks the device authorization endpoint for a code, and checks the answer. The user types the code and
// opens the address, so each is made plain text and a safe address.
func (c *Client) authorize(ctx context.Context) (deviceAnswer, error) {
	var d deviceAnswer
	status, err := postForm(ctx, c.HTTP, c.Provider.DeviceEndpoint, url.Values{"client_id": {c.ID}, "scope": {c.Scope}}, &d)
	switch {
	case err != nil:
		return d, fmt.Errorf("device authorization: %w", err)
	case status != http.StatusOK || d.Error != "":
		return d, fmt.Errorf("%w: the provider refused the device authorization: %s", ErrSignIn, describe(tokenAnswer{Error: d.Error}, status))
	case d.DeviceCode == "" || d.UserCode == "":
		return d, fmt.Errorf("%w: the device authorization has no device_code or user_code", ErrSignIn)
	case !safeURL(d.VerificationURI):
		return d, fmt.Errorf("%w: the verification_uri is not a plain https address", ErrSignIn)
	}
	d.UserCode = printable(d.UserCode)
	if !safeURL(d.VerificationURIComplete) {
		d.VerificationURIComplete = ""
	}
	return d, nil
}
