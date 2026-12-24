// Package portal is the owner's web portal (docs/portal.md, docs/design.md section 12). It serves server-rendered
// pages and the JSON API that the pages use, on a listener of its own behind the edge's SSO.
package portal

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	relaycap "github.com/Altirix/switchboard/internal/cap/relay"

	"github.com/Altirix/switchboard/internal/authz"
	cachecap "github.com/Altirix/switchboard/internal/cap/cache"
	recordscap "github.com/Altirix/switchboard/internal/cap/records"
	sharedcap "github.com/Altirix/switchboard/internal/cap/shared"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/render"
	"github.com/Altirix/switchboard/internal/store"
)

// Headers of the portal's trust and CSRF rules (docs/design.md, section 12.3).
const (
	HeaderUser    = "X-Forwarded-User"
	HeaderRequest = "X-Portal-Request"
)

// Options are the parts that a test can replace.
type Options struct {
	Log *slog.Logger
	Now func() time.Time
	// Units is the units manager, or nil when no kind has the units capability.
	Units *unitscap.Manager
	// Cache is the cache manager, or nil when no kind has the cache capability.
	Cache *cachecap.Manager
	// Changes is the change requests, or nil when no kind has the shared capability.
	Changes *sharedcap.Book
	// Records is the state of the records reducer, or nil when no kind has the records capability. It needs Units.
	Records *recordscap.Book
	// Relay is what the relay reports, or nil when no kind has the relay capability. Without it the portal shows no
	// relay state and no deploy keys.
	Relay *relaycap.Book
	// Heartbeat is the time between two keep-alive comments on the event stream.
	Heartbeat time.Duration
	// Version is the gateway's version, for GET /api/v1/version and the Hosts page.
	Version string
	// Client reads the peers and the metrics store. The default has a timeout and follows no redirect.
	Client *http.Client
	// UID gives the gateway's user, which must own the hosts' token files. The default is os.Geteuid.
	UID func() int
}

// Portal is the portal's HTTP handler.
type Portal struct {
	srv     *gateway.Server
	cfg     gateway.PortalListener
	store   *store.Store
	opt     Options
	trusted []netip.Prefix
	key     []byte
	mux     *http.ServeMux
	// peerMux holds the requests under a peer that the hub answers as the peer's client.
	peerMux *http.ServeMux
	pages   *pages
	// stateDir and git read the projects' caches, for the branches and the evidence.
	stateDir string
	git      gitx.Git
	// evidence holds where each kind with evidence keeps it.
	evidence map[string]evidenceKind
	// budget is the memory budget.
	budget int64
	// kinds are the kinds of the config. hasStore, hasGit and hasViews are true when one of them has the store, a git
	// workspace or a view.
	kinds                      map[string]gateway.Kind
	hasStore, hasGit, hasViews bool
	// csp is the Content-Security-Policy of each answer. It lets a page frame the views' origins only: frames.
	csp    string
	frames []string
	// renders makes the images of the render views, or is nil when no kind has one.
	renders *render.Manager
	// hub is, on a peer, the hub that may call this portal. hosts are, on the hub, the gateways it shows.
	hub   *hubAuth
	hosts hostBook
	// endpointsCache keeps the last read of the metrics store.
	endpointsCache endpointsCache
	// scopes are, on the hub, the scopes and their keys. A peer has none.
	scopes *authz.Authz
}

// fill sets each option that the caller left empty to its default.
func (opt *Options) fill() {
	if opt.Log == nil {
		opt.Log = slog.New(slog.DiscardHandler)
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Heartbeat <= 0 {
		opt.Heartbeat = 20 * time.Second
	}
	if opt.Client == nil {
		// A redirect is not followed: it could take the hub's token to another service of the peer's host.
		opt.Client = &http.Client{Timeout: peerTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if opt.UID == nil {
		opt.UID = os.Geteuid
	}
}

// New makes the portal of a gateway. cfg.Portal must be set.
func New(ctx context.Context, srv *gateway.Server, cfg gateway.Config, st *store.Store, opt Options) (*Portal, error) {
	if cfg.Portal == nil {
		return nil, errors.New("portal: no portal in the config")
	}
	trusted, err := cfg.Portal.Prefixes()
	if err != nil {
		return nil, err
	}
	opt.fill()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	pg, err := loadPages()
	if err != nil {
		return nil, err
	}
	p := &Portal{
		srv: srv, cfg: *cfg.Portal, store: st, opt: opt, trusted: trusted, key: key, pages: pg, kinds: cfg.Kinds,
		stateDir: cfg.StateDir, git: gitx.Git{Path: cfg.Git}, evidence: evidenceKinds(cfg), budget: cfg.MemoryBudget,
	}
	for _, k := range cfg.Kinds {
		p.hasStore = p.hasStore || k.Has("store")
		p.hasGit = p.hasGit || k.Workspace == "git"
		p.hasViews = p.hasViews || k.View != nil
		if k.View != nil && k.View.Type == gateway.ViewRender && p.renders == nil {
			p.renders = render.New(&cfg, p.git, srv.BuildRunner())
			p.renders.Log, p.renders.Now = opt.Log, opt.Now
		}
	}
	p.frames = frameSources(cfg)
	p.csp = pageCSP(p.frames)
	if err := p.initScopes(ctx, cfg); err != nil {
		return nil, err
	}
	p.routes()
	return p, nil
}

type userKey struct{}

// viaHubKey is the context key of whether the request came from the hub, with its token.
type viaHubKey struct{}

func viaHub(ctx context.Context) bool {
	v, _ := ctx.Value(viaHubKey{}).(bool)
	return v
}

func user(ctx context.Context) string {
	u, _ := ctx.Value(userKey{}).(string)
	return u
}

// ServeHTTP checks where the request comes from, who sent it and, for a change, that the portal's own page sent it.
func (p *Portal) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fromHubAddr, viaHub := p.fromHub(r)
	switch {
	case fromHubAddr && !viaHub:
		http.Error(w, "A request from the hub needs the hub's token.", http.StatusForbidden)
		return
	case !viaHub && !p.fromEdge(r):
		http.Error(w, "The portal answers only the edge. Open it through the edge's address.", http.StatusForbidden)
		return
	}
	if r.URL.Path == authz.CheckPath && p.scopes != nil && !viaHub {
		p.scopes.ServeHTTP(w, r)
		return
	}
	if !viaHub && !p.ownName(r.Host) {
		http.Error(w, "The portal does not answer to this host name. Its owner can add the name to portal.publicNames.", http.StatusMisdirectedRequest)
		return
	}
	u := strings.TrimSpace(r.Header.Get(HeaderUser))
	if u == "" || len(u) > 200 || strings.ContainsFunc(u, func(c rune) bool { return c < ' ' || c == 0x7f }) {
		http.Error(w, "No signed-in user. The edge must set "+HeaderUser+".", http.StatusUnauthorized)
		return
	}
	ctx := context.WithValue(context.WithValue(r.Context(), userKey{}, u), hubKey{}, p.hubFromRequest(r, viaHub))
	ctx = context.WithValue(ctx, viaHubKey{}, viaHub)
	r = r.WithContext(ctx)
	if pe := p.peerOf(r.URL.Path); pe != nil {
		p.servePeer(w, r, u, pe)
		return
	}
	// Each page names the API under its host, so that the hub can pass it on to the right peer.
	if rest, ok := strings.CutPrefix(r.URL.Path, "/"+p.cfg.Host+"/api/"); ok {
		r.URL.Path, r.URL.RawPath = "/api/"+rest, ""
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if status, err := p.checkChange(w, r, p.token(u)); err != nil {
			http.Error(w, "Refused: "+err.Error(), status)
			return
		}
		r = whole(r)
	}
	p.secure(w.Header())
	p.mux.ServeHTTP(w, r)
}

// secure sets the headers that protect the portal's origin. ServeHTTP sets them on each answer of this portal, and
// render on each page, also one that the hub makes for a peer's path.
func (p *Portal) secure(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Content-Security-Policy", p.csp)
}

// pageCSP is the Content-Security-Policy of a page, of this portal or of a peer through the hub. Script, style and
// fonts come only from the portal's origin, where only the files of /static have a type that runs: no inline
// script, no eval, no worker and no plugin. A page may frame only the origins of frames, or else its own.
func pageCSP(frames []string) string {
	csp := "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; object-src 'none'; worker-src 'none'; " +
		"frame-ancestors 'none'; form-action 'self'; base-uri 'none'"
	if len(frames) > 0 {
		csp += "; frame-src " + strings.Join(frames, " ")
	}
	return csp
}

// ownName reports whether a request's Host names the portal: a name of portal.publicNames, the name in mcpBase,
// localhost or an IP address. A site that points its own name at the portal (DNS rebinding) always sends that name,
// so a page of it never counts as the portal's own.
func (p *Portal) ownName(host string) bool {
	u := url.URL{Host: host}
	name := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if _, err := netip.ParseAddr(name); err == nil || name == "localhost" || slices.Contains(p.cfg.PublicNames, name) {
		return true
	}
	base, err := url.Parse(p.cfg.MCPBase)
	return err == nil && name != "" && name == strings.ToLower(base.Hostname())
}

func (p *Portal) fromEdge(r *http.Request) bool { return gateway.FromPrefixes(r, p.trusted) }

// maxForm is the largest body of a page form. Only the upload of a sample may be larger.
const maxForm = 1 << 20

// checkChange is the CSRF defence: the Origin, or else the Referer, must be the portal's own, and a change must
// carry the X-Portal-Request header (API) or the form token (pages). A page form other than the upload must be a
// URL-encoded body of at most maxForm, which it reads whole, so that no handler reads a part of it. It gives the
// status of a refusal. token is the form token that a page must send.
func (p *Portal) checkChange(w http.ResponseWriter, r *http.Request, token string) (int, error) {
	src := r.Header.Get("Origin")
	if src == "" {
		src = r.Header.Get("Referer")
	}
	if src != "" {
		if err := sameSite(r, src); err != nil {
			return http.StatusForbidden, err
		}
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		if r.Header.Get(HeaderRequest) != "1" {
			return http.StatusForbidden, errors.New("a change through the API needs the header " + HeaderRequest + ": 1")
		}
		return 0, nil
	}
	tok := r.URL.Query().Get("csrf")
	// The upload of a sample is a file, not a form. A hub without samples of its own passes on an upload to a peer too.
	if r.URL.Path != "/"+p.cfg.Host+"/samples" {
		if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
			return http.StatusUnsupportedMediaType, errors.New("a page form must be URL-encoded")
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxForm)
		if err := r.ParseForm(); err != nil {
			if status := statusOf(err); status == http.StatusRequestEntityTooLarge {
				return status, err
			}
			return http.StatusBadRequest, err
		}
		tok = cmp.Or(tok, r.PostFormValue("csrf"))
	}
	// A change through the hub was checked by the hub, with its own form token.
	if !viaHub(r.Context()) && !hmac.Equal([]byte(tok), []byte(token)) {
		return http.StatusForbidden, errors.New("the form is old or from another site. Reload the page and try again")
	}
	return 0, nil
}

// servePeer passes a request under a peer on to it. The hub's page made a change, so the hub checks the change
// with its own form token. The peer trusts the hub.
func (p *Portal) servePeer(w http.ResponseWriter, r *http.Request, u string, pe *peer) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if status, err := p.checkPeerChange(w, r, p.peerToken(u, pe), pe); err != nil {
			http.Error(w, "Refused: "+err.Error(), status)
			return
		}
	}
	if _, pattern := p.peerMux.Handler(r); pattern != "" {
		p.secure(w.Header())
		p.peerMux.ServeHTTP(w, whole(r))
		return
	}
	p.passToPeer(w, r, pe)
}

// whole gives a request for a change that goes on when the owner closes the page. A change can have more than one step,
// such as a removed project and then its scopes, and the owner's browser must not stop it between two of them.
func whole(r *http.Request) *http.Request { return r.WithContext(context.WithoutCancel(r.Context())) }

// checkPeerChange is checkChange for a change of a peer's page or API through the hub. It checks the request as if
// it were for this portal's own path, then gives the peer the form that it read.
func (p *Portal) checkPeerChange(w http.ResponseWriter, r *http.Request, token string, pe *peer) (int, error) {
	rest := strings.TrimPrefix(r.URL.Path, "/"+pe.name)
	own := r.Clone(r.Context())
	own.URL.Path, own.URL.RawPath = "/"+p.cfg.Host+rest, ""
	if after, ok := strings.CutPrefix(rest, "/api/"); ok {
		own.URL.Path = "/api/" + after
	}
	status, err := p.checkChange(w, own, token)
	if err == nil && own.PostForm != nil {
		body := own.PostForm.Encode()
		r.Body, r.ContentLength = io.NopCloser(strings.NewReader(body)), int64(len(body))
		r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	return status, err
}

// sameSite checks that src, an Origin or a Referer, names the host of the request: the portal's own page.
func sameSite(r *http.Request, src string) error {
	if o, err := url.Parse(src); err != nil || o.Host != r.Host {
		return fmt.Errorf("the request came from another site (%s)", src)
	}
	return nil
}

// token is the form token of a user. It changes when the portal restarts.
func (p *Portal) token(u string) string {
	m := hmac.New(sha256.New, p.key)
	m.Write([]byte(u))
	return hex.EncodeToString(m.Sum(nil))
}

// peerToken is the form token of a user on the pages of a peer. The peer chooses what such a page shows, so its forms
// can change nothing but that peer: the hub and each other peer refuse this token. A user holds no control character,
// so no user's own token is the same.
func (p *Portal) peerToken(u string, pe *peer) string { return p.token(u + "\x00" + pe.name) }

func (p *Portal) audit(r *http.Request, e gateway.AuditEntry) {
	e.Actor = user(r.Context())
	p.srv.Audit(e)
}

// record audits e as the request's user and gives err back. When err is not nil, the entry has the result and the
// error's text.
func (p *Portal) record(r *http.Request, e gateway.AuditEntry, result string, err error) error {
	return p.recordAs(user(r.Context()), e, result, err)
}

// recordAs is record for an actor that is not a request's user, such as the hub.
func (p *Portal) recordAs(actor string, e gateway.AuditEntry, result string, err error) error {
	e.Actor = actor
	if err != nil {
		e.Result, e.Detail = result, err.Error()
	}
	p.srv.Audit(e)
	return err
}

// link is a path under the portal's host: of a page, or of the API that a page links to. The hub passes it on to the
// right peer.
func (p *Portal) link(path string) string {
	return "/" + p.cfg.Host + path
}

// mcpAddress is the address that agents use for a project.
func (p *Portal) mcpAddress(project string) string {
	return p.mcpBase() + "/" + project + "/mcp"
}

// mcpBase is the address that agents use for this gateway, or a placeholder.
func (p *Portal) mcpBase() string {
	if p.cfg.MCPBase == "" {
		return "https://<edge>/" + p.cfg.Host
	}
	return p.cfg.MCPBase
}

// endpointAddresses gives the address of each named endpoint of a project's kind, by name (docs/gateway.md,
// section 3.1). A kind without endpoints gives nil.
func (p *Portal) endpointAddresses(pr gateway.Project) map[string]string {
	k := p.kind(pr.Kind)
	if len(k.Endpoints) == 0 {
		return nil
	}
	out := make(map[string]string, len(k.Endpoints))
	for name := range k.Endpoints {
		out[name] = p.mcpAddress(pr.Name + "/" + name)
	}
	return out
}

// kind gives the config of a kind. A kind that is not in the config has nothing.
func (p *Portal) kind(name string) *gateway.Kind {
	k := p.kinds[name]
	return &k
}

// usesRelay reports whether a kind uses the relay, so that its projects have a deploy key.
func (p *Portal) usesRelay(kind string) bool { return p.opt.Relay != nil && p.kind(kind).Has("relay") }
