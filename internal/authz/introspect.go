package authz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/guard"
)

// This file asks the identity provider who an OAuth access token belongs to, with token introspection (RFC 7662).
// The hub reads no token itself: a provider can sign its tokens or encrypt them, and can end one before its time.

const (
	// maxToken is the longest token that the check passes on to the provider.
	maxToken = 8 << 10
	// maxIntrospection bounds the provider's answer.
	maxIntrospection = 64 << 10
	// introspectTimeout limits one question to the provider, so that a request of an agent does not hang on it.
	introspectTimeout = 5 * time.Second
)

// Identity is the identity provider whose access tokens open scopes.
type Identity struct {
	// URL is the provider's introspection endpoint.
	URL string
	// Issuer and Audience are the issuer and the client that a token must be for.
	Issuer, Audience string
	// Scope is the OAuth scope that a token must hold, such as "sb".
	Scope string
	// Client asks the provider. It must follow no redirect: a redirect could take a token to another address.
	Client *http.Client
	Log    *slog.Logger
}

// errToken is a token that the provider does not know, or that is not for this hub. Any other error means that the
// provider gave no usable answer.
var errToken = errors.New("no valid sign-in token")

// holder is who a token belongs to, and the OAuth scopes that it holds.
type holder struct {
	user   string
	grants []string
}

// audience is the aud of an answer: one string, or a list of them.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*a = audience{one}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(a))
}

// introspection is the provider's answer (RFC 7662, section 2.2).
type introspection struct {
	Active   bool     `json:"active"`
	Issuer   string   `json:"iss"`
	Audience audience `json:"aud"`
	Subject  string   `json:"sub"`
	Scope    string   `json:"scope"`
	Expiry   float64  `json:"exp"`
}

// introspect asks the provider about a token.
func (id *Identity) introspect(ctx context.Context, token string, now time.Time) (holder, error) {
	ctx, cancel := context.WithTimeout(ctx, introspectTimeout)
	defer cancel()
	form := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, id.URL, strings.NewReader(form.Encode()))
	if err != nil {
		return holder{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := id.Client.Do(req)
	if err != nil {
		return holder{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest, http.StatusUnauthorized:
		// Kanidm answers so for a token that it did not make, where RFC 7662 has "active": false.
		return holder{}, errToken
	default:
		return holder{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := guard.ReadAll(resp.Body, maxIntrospection)
	if err != nil {
		return holder{}, err
	}
	var in introspection
	if err := json.Unmarshal(b, &in); err != nil {
		return holder{}, fmt.Errorf("the answer is not an introspection: %w", err)
	}
	if !in.Active || in.Issuer != id.Issuer || !slices.Contains(in.Audience, id.Audience) ||
		(in.Expiry != 0 && in.Expiry <= float64(now.Unix())) || !validUser(in.Subject) {
		return holder{}, errToken
	}
	return holder{user: in.Subject, grants: strings.Fields(in.Scope)}, nil
}

// bearer gives the OAuth token of a request, or "" when it has none that a provider could have made: one
// Authorization header, with the characters of RFC 6750, section 2.1. A scope key is not a token.
func bearer(h http.Header) string {
	v := h.Values("Authorization")
	if len(v) != 1 {
		return ""
	}
	scheme, token, _ := strings.Cut(v[0], " ")
	if !strings.EqualFold(scheme, "Bearer") || len(token) > maxToken || strings.HasPrefix(token, KeyPrefix) ||
		strings.ContainsFunc(token, func(c rune) bool {
			return (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && !strings.ContainsRune("-._~+/=", c)
		}) {
		return ""
	}
	return token
}
