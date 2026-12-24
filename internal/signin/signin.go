// Package signin gets an OAuth access token for a command-line client of Switchboard (docs/gateway.md, section 10.5).
// It works with any OpenID Connect provider: it reads the provider's discovery document, then signs in with the
// device authorization grant (RFC 8628) when the provider has it, or else in a browser with PKCE and a loopback
// address (RFC 8252). It keeps the tokens in a file of the user's own, and refreshes the access token when it is
// near its end. A client that cannot run a sign-in itself uses the token through `switchboard auth token`, `header`
// or `proxy`.
package signin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Altirix/switchboard/internal/guard"
)

// maxBody bounds each answer of the provider.
const maxBody = 1 << 20

// Provider is what a sign-in needs of the provider's discovery document.
type Provider struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	// DeviceEndpoint is "" when the provider has no device authorization grant.
	DeviceEndpoint string `json:"device_authorization_endpoint,omitempty"`
}

// Client is a public OAuth client of a provider: no secret, as a command-line client cannot keep one.
type Client struct {
	HTTP     *http.Client
	Provider Provider
	ID       string
	// Scope is the space-separated scopes to ask for, such as "openid sb".
	Scope string
	Now   func() time.Time
	// Wait waits between two polls of the device grant. Nil waits on a timer.
	Wait func(ctx context.Context, d time.Duration) error
}

// Token is what the provider gave, with the time when the access token ends.
type Token struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	Expiry       time.Time `json:"expiry,omitzero"`
}

// tokenAnswer is the token endpoint's answer, or its error (RFC 6749, section 5).
type tokenAnswer struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
	ExpiresIn    int64  `json:"expires_in"`
	Error        string `json:"error"`
	Description  string `json:"error_description"`
}

// ErrSignIn starts the error of each sign-in that the provider refused or that ended. Then the user signs in again.
var ErrSignIn = errors.New("sign-in")

// Discover reads the provider's discovery document. The issuer in it must be the one asked for.
func Discover(ctx context.Context, hc *http.Client, issuer string) (Provider, error) {
	issuer = strings.TrimSuffix(issuer, "/")
	if err := checkURL(issuer); err != nil {
		return Provider{}, fmt.Errorf("issuer: %w", err)
	}
	var p Provider
	if err := getJSON(ctx, hc, issuer+"/.well-known/openid-configuration", &p); err != nil {
		return Provider{}, fmt.Errorf("discovery of %s: %w", issuer, err)
	}
	if strings.TrimSuffix(p.Issuer, "/") != issuer {
		return Provider{}, fmt.Errorf("discovery of %s names the issuer %q", issuer, p.Issuer)
	}
	for name, u := range map[string]string{"token_endpoint": p.TokenEndpoint, "authorization_endpoint": p.AuthorizationEndpoint} {
		if err := checkURL(u); err != nil {
			return Provider{}, fmt.Errorf("discovery of %s: %s: %w", issuer, name, err)
		}
	}
	if p.DeviceEndpoint != "" {
		if err := checkURL(p.DeviceEndpoint); err != nil {
			return Provider{}, fmt.Errorf("discovery of %s: device_authorization_endpoint: %w", issuer, err)
		}
	}
	return p, nil
}

// checkURL refuses an address that is not https, but for a loopback host, which a test or a local provider uses.
func checkURL(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Host == "":
		return fmt.Errorf("%q is not an address", raw)
	case u.Scheme == "https":
		return nil
	case u.Scheme == "http" && isLoopback(u.Hostname()):
		return nil
	}
	return fmt.Errorf("%q must use https", raw)
}

func isLoopback(host string) bool { return host == "localhost" || host == "127.0.0.1" || host == "::1" }

// Refresh gives a new token for a refresh token. A provider that sends no new refresh token keeps the old one.
func (c *Client) Refresh(ctx context.Context, refresh string) (Token, error) {
	if refresh == "" {
		return Token{}, fmt.Errorf("%w: no refresh token: sign in again", ErrSignIn)
	}
	t, err := c.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	if err != nil {
		return Token{}, err
	}
	if t.RefreshToken == "" {
		t.RefreshToken = refresh
	}
	return t, nil
}

// exchange posts a grant to the token endpoint and gives the token.
func (c *Client) exchange(ctx context.Context, form url.Values) (Token, error) {
	a, status, err := c.postToken(ctx, form)
	if err != nil {
		return Token{}, err
	}
	if a.Error != "" || status != http.StatusOK || a.AccessToken == "" {
		return Token{}, fmt.Errorf("%w: the provider refused: %s", ErrSignIn, describe(a, status))
	}
	return c.token(a), nil
}

// postToken posts a form to the token endpoint with the client's id, and reads the answer, an error too.
func (c *Client) postToken(ctx context.Context, form url.Values) (tokenAnswer, int, error) {
	form.Set("client_id", c.ID)
	var a tokenAnswer
	status, err := postForm(ctx, c.HTTP, c.Provider.TokenEndpoint, form, &a)
	return a, status, err
}

func (c *Client) token(a tokenAnswer) Token {
	t := Token{AccessToken: a.AccessToken, RefreshToken: a.RefreshToken, TokenType: a.TokenType, Scope: a.Scope}
	if a.ExpiresIn > 0 {
		t.Expiry = c.Now().Add(time.Duration(a.ExpiresIn) * time.Second).UTC()
	}
	return t
}

// describe names an error answer for the user. The provider's text is made printable first.
func describe(a tokenAnswer, status int) string {
	a.Error, a.Description = printable(a.Error), printable(a.Description)
	switch {
	case a.Error != "" && a.Description != "":
		return a.Error + ": " + a.Description
	case a.Error != "":
		return a.Error
	case a.AccessToken == "" && status == http.StatusOK:
		return "no access token"
	}
	return fmt.Sprintf("HTTP %d", status)
}

// printable replaces each control character of a provider's text with "?", so that the text cannot drive the
// user's terminal when the command prints it.
func printable(s string) string {
	return strings.Map(func(c rune) rune {
		if unicode.IsControl(c) || c == utf8.RuneError {
			return '?'
		}
		return c
	}, s)
}

func getJSON(ctx context.Context, hc *http.Client, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	status, err := do(hc, req, v)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("HTTP %d", status)
	}
	return err
}

func postForm(ctx context.Context, hc *http.Client, u string, form url.Values, v any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	return do(hc, req, v)
}

// errRedirect refuses a redirect of the provider. A redirect of a POST could send the code verifier or the refresh
// token to another address, maybe without TLS.
var errRedirect = errors.New("the provider answered with a redirect, which a sign-in does not follow")

// do sends a request and reads a JSON answer of at most maxBody into v. An answer that is not JSON is an error. It
// follows no redirect.
func do(hc *http.Client, req *http.Request, v any) (int, error) {
	once := *hc
	once.CheckRedirect = func(*http.Request, []*http.Request) error { return errRedirect }
	resp, err := once.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := guard.ReadAll(resp.Body, maxBody)
	if err != nil {
		return resp.StatusCode, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return resp.StatusCode, fmt.Errorf("HTTP %d, not JSON", resp.StatusCode)
	}
	return resp.StatusCode, nil
}
