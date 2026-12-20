package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/Altirix/switchboard/internal/signin"
)

// This file is `switchboard auth`: the sign-in of a command-line client with OAuth (docs/gateway.md, section 10.5).

const authUsage = `usage:
  switchboard auth login -issuer <url> -client-id <id> [-scope "openid sb"] [-profile default] [-browser [-listen 127.0.0.1:8765]]
  switchboard auth token [-profile default]                      print a fresh access token
  switchboard auth header [-profile default] [-json]             print the Authorization header
  switchboard auth proxy -upstream <url> [-listen 127.0.0.1:8770] [-profile default]
                                                                 a local MCP proxy that adds the token, on
                                                                 http://<listen>/<the profile's secret>

login uses the provider's device grant when it has one, else a browser sign-in on a loopback address.
The tokens are in $XDG_CONFIG_HOME/switchboard/auth (or ~/.config/switchboard/auth), mode 0600.`

// authTimeout bounds one call to the provider, and a whole sign-in.
const (
	authTimeout   = 30 * time.Second
	signInTimeout = 15 * time.Minute
)

// authDir gives the folder of the profiles.
func authDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "switchboard", "auth"), nil
}

func authCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	sub, rest, ok := cutFirst(args)
	if !ok {
		_, _ = fmt.Fprintln(stderr, authUsage)
		return 2
	}
	dir, err := authDir()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "switchboard auth:", err)
		return 1
	}
	a := authEnv{store: signin.Store{Dir: dir}, http: &http.Client{Timeout: authTimeout}, now: time.Now, stdout: stdout, stderr: stderr}
	switch sub {
	case "login":
		return a.login(ctx, rest)
	case "token", "header":
		return a.print(ctx, sub, rest)
	case "proxy":
		return a.proxy(ctx, rest)
	}
	_, _ = fmt.Fprintln(stderr, authUsage)
	return 2
}

// cutFirst gives the first argument and the rest, or false when there is none.
func cutFirst(args []string) (first string, rest []string, ok bool) {
	for i, a := range args {
		return a, args[i+1:], true
	}
	return "", nil, false
}

// authEnv is what the auth commands use, so that a test can give its own.
type authEnv struct {
	store signin.Store
	http  *http.Client
	now   func() time.Time
	// wait is the wait between two polls of the device grant. Nil waits on a timer.
	wait           func(context.Context, time.Duration) error
	stdout, stderr io.Writer
}

func (a authEnv) fail(err error) int {
	_, _ = fmt.Fprintln(a.stderr, "switchboard auth:", err)
	return 1
}

func (a authEnv) flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("auth "+name, flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	return fs
}

func (a authEnv) client() *signin.Client {
	return &signin.Client{HTTP: a.http, Now: a.now, Wait: a.wait}
}

func (a authEnv) login(ctx context.Context, args []string) int {
	fs := a.flags("login")
	issuer := fs.String("issuer", "", "the provider's issuer address")
	clientID := fs.String("client-id", "", "the OAuth client, a public client of the provider")
	scope := fs.String("scope", "openid sb", "the scopes to ask for")
	profile := fs.String("profile", "default", "the name of this sign-in")
	browser := fs.Bool("browser", false, "use a browser, also when the provider has the device grant")
	listen := fs.String("listen", "127.0.0.1:8765", "the loopback address of the browser sign-in's redirect")
	if err := fs.Parse(args); err != nil || *issuer == "" || *clientID == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(a.stderr, authUsage)
		return 2
	}
	if host, _, err := net.SplitHostPort(*listen); err != nil || !net.ParseIP(host).IsLoopback() {
		return a.fail(fmt.Errorf("-listen %q must be a loopback address with a port", *listen))
	}
	ctx, cancel := context.WithTimeout(ctx, signInTimeout)
	defer cancel()
	p, err := signin.Discover(ctx, a.http, *issuer)
	if err != nil {
		return a.fail(err)
	}
	c := a.client()
	c.Provider, c.ID, c.Scope = p, *clientID, *scope
	var tok signin.Token
	if p.DeviceEndpoint != "" && !*browser {
		tok, err = c.Device(ctx, func(d signin.DevicePrompt) {
			_, _ = fmt.Fprintf(a.stderr, "Open %s and enter the code %s\n", d.VerificationURI, d.UserCode)
			if d.VerificationURIComplete != "" {
				_, _ = fmt.Fprintf(a.stderr, "Or open %s\n", d.VerificationURIComplete)
			}
		})
	} else {
		tok, err = c.Browser(ctx, *listen, func(u string) {
			_, _ = fmt.Fprintf(a.stderr, "Open this address in a browser. From another machine, first forward the port: ssh -L %s:%s <this host>\n%s\n",
				portOf(*listen), *listen, u)
		})
	}
	if err != nil {
		return a.fail(err)
	}
	saved := signin.Profile{Issuer: *issuer, Provider: p, ClientID: *clientID, Scope: *scope, Token: tok}
	if old, err := a.store.Load(*profile); err == nil {
		saved.ProxySecret = old.ProxySecret
	}
	if err := a.store.Save(*profile, saved); err != nil {
		return a.fail(err)
	}
	_, _ = fmt.Fprintf(a.stderr, "Signed in. Profile %s is saved.\n", *profile)
	return 0
}

func portOf(listen string) string {
	_, port, _ := net.SplitHostPort(listen)
	return port
}

// print prints a fresh token, or the Authorization header with it.
func (a authEnv) print(ctx context.Context, what string, args []string) int {
	fs := a.flags(what)
	profile := fs.String("profile", "default", "the name of the sign-in")
	asJSON := false
	if what == "header" {
		fs.BoolVar(&asJSON, "json", false, `print {"Authorization": "Bearer <token>"}, for a client's headers helper`)
	}
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(a.stderr, authUsage)
		return 2
	}
	tok, err := a.store.Fresh(ctx, a.client(), *profile)
	if err != nil {
		return a.fail(err)
	}
	switch {
	case what == "token":
		_, _ = fmt.Fprintln(a.stdout, tok)
	case asJSON:
		_ = json.NewEncoder(a.stdout).Encode(map[string]string{"Authorization": "Bearer " + tok})
	default:
		_, _ = fmt.Fprintln(a.stdout, "Authorization: Bearer "+tok)
	}
	return 0
}

func (a authEnv) proxy(ctx context.Context, args []string) int {
	fs := a.flags("proxy")
	profile := fs.String("profile", "default", "the name of the sign-in")
	upstream := fs.String("upstream", "", "the edge's MCP address, such as https://edge.example/sb")
	listen := fs.String("listen", "127.0.0.1:8770", "the loopback address of the proxy")
	if err := fs.Parse(args); err != nil || *upstream == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(a.stderr, authUsage)
		return 2
	}
	up, err := url.Parse(*upstream)
	if err != nil || up.Scheme != "https" || up.Host == "" {
		return a.fail(fmt.Errorf("-upstream %q must be an https address", *upstream))
	}
	if host, _, err := net.SplitHostPort(*listen); err != nil || !net.ParseIP(host).IsLoopback() {
		return a.fail(fmt.Errorf("-listen %q must be a loopback address with a port: the proxy adds your token", *listen))
	}
	secret, err := a.store.ProxySecret(*profile)
	if err != nil {
		return a.fail(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", *listen)
	if err != nil {
		return a.fail(err)
	}
	h := signin.Proxy(up, secret, func(ctx context.Context) (string, error) { return a.store.Fresh(ctx, a.client(), *profile) })
	srv := &http.Server{Handler: h, ReadHeaderTimeout: authTimeout}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	// The address holds the secret: give it to the client as its MCP address, and to no one else.
	_, _ = fmt.Fprintf(a.stderr, "Proxy on http://%s/%s, to %s\n", ln.Addr(), secret, up)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return a.fail(err)
	}
	return 0
}
