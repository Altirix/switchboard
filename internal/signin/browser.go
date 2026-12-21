package signin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"time"
)

// This file is the sign-in in a browser: the authorization code grant with PKCE (RFC 7636), and a redirect to a
// loopback address of this process (RFC 8252). A user on another machine forwards the port, such as with ssh -L.

// callbackPath is the path of the redirect.
const callbackPath = "/callback"

// Browser signs the user in through a browser. It listens on listen, such as "127.0.0.1:8765", and calls show with the address
// that the user must open. The provider must accept the redirect http://<listen>/callback for the client.
func (c *Client) Browser(ctx context.Context, listen string, show func(authURL string)) (Token, error) {
	page, err := url.Parse(c.Provider.AuthorizationEndpoint)
	if err != nil {
		return Token{}, err
	}
	verifier, state := random(), random()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", listen)
	if err != nil {
		return Token{}, err
	}
	redirect := "http://" + ln.Addr().String() + callbackPath
	got := make(chan url.Values, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: callback(state, got)}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	sum := sha256.Sum256([]byte(verifier))
	// The endpoint may have a query of its own (RFC 6749, section 3.1).
	q := page.Query()
	maps.Copy(q, url.Values{
		"response_type": {"code"}, "client_id": {c.ID}, "redirect_uri": {redirect}, "scope": {c.Scope}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	})
	page.RawQuery = q.Encode()
	show(page.String())

	var v url.Values
	select {
	case <-ctx.Done():
		return Token{}, ctx.Err()
	case v = <-got:
	}
	if e := v.Get("error"); e != "" {
		return Token{}, fmt.Errorf("%w: the provider refused: %s", ErrSignIn, printable(e))
	}
	return c.exchange(ctx, url.Values{
		"grant_type": {"authorization_code"}, "code": {v.Get("code")}, "redirect_uri": {redirect}, "code_verifier": {verifier},
	})
}

// callback takes the first redirect with the right state, and sends its query on got.
func callback(state string, got chan<- url.Values) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != callbackPath || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			http.Error(w, "Not this sign-in.", http.StatusBadRequest)
			return
		}
		if q.Get("code") == "" && q.Get("error") == "" {
			http.Error(w, "No code.", http.StatusBadRequest)
			return
		}
		select {
		case got <- q:
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("Signed in. You can close this page.\n"))
		default:
			http.Error(w, "This sign-in is done.", http.StatusConflict)
		}
	})
}

// random gives 32 random bytes in base64url: a PKCE verifier or a state.
func random() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // It never fails: it crashes the program instead.
	return base64.RawURLEncoding.EncodeToString(b)
}
