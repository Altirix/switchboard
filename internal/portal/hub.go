package portal

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/names"
)

// This file is the hub: one portal for the gateways of several hosts (docs/design.md, section 12.7). The hub reads
// each peer's host API for the Hosts page, and passes the owner's requests under /<peer>/ on to that peer.

const (
	// HeaderHub names the hub on a request that it passes on to a peer.
	HeaderHub = "X-Switchboard-Hub"
	// HeaderHosts lists the hub's hosts on a request that it passes on to a peer.
	HeaderHosts = "X-Switchboard-Hosts"
	// hubUser is the user that the hub names when it reads a peer for itself, not for the owner.
	hubUser = "switchboard-hub"
	// peerEvery is the time between two reads of a peer, and peerBackoff the longest wait after failed reads.
	peerEvery   = 15 * time.Second
	peerBackoff = 5 * time.Minute
	// peerTimeout limits one read of a peer.
	peerTimeout = 10 * time.Second
)

// VersionInfo is what a gateway's portal tells about itself (GET /api/v1/version).
type VersionInfo struct {
	Host    string `json:"host"`
	Version string `json:"version"`
	// Capabilities are the capabilities of the gateway's kinds, sorted.
	Capabilities []string `json:"capabilities"`
}

// HostInfo is a row of the Hosts page (GET /api/v1/host).
type HostInfo struct {
	VersionInfo
	Kinds  []string `json:"kinds"`
	Live   int      `json:"live"`
	Max    int      `json:"max"`
	Parked int      `json:"parked"`
	// Memory is what the servers use now, and Budget the gateway's memory budget, both in bytes. Budget is 0 when
	// the gateway has none.
	Memory int64 `json:"memory"`
	Budget int64 `json:"budget"`
	// CPU is the cores that the servers use now, of Cores.
	CPU      float64 `json:"cpu"`
	Cores    int     `json:"cores"`
	Draining bool    `json:"draining"`
	// Ready is the result of the gateway's readiness probe. It is nil from a gateway older than the probe.
	Ready *gateway.Readiness `json:"ready,omitempty"`
	// MCPBase is the address that agents use for this gateway. Its path is where the edge's check finds the host's
	// projects.
	MCPBase string `json:"mcpBase,omitempty"`
	// Projects are the gateway's projects, for the scopes of the hub. A gateway before 0.5 sends none, not an empty
	// list. Scopes are the scopes that hold each project, as the hub last sent them.
	Projects []HostProject       `json:"projects"`
	Scopes   map[string][]string `json:"scopes,omitempty"`
	// Runners are the gateway's remote runners. An older gateway gives none.
	Runners []gateway.RunnerInfo `json:"runners,omitempty"`
	// Sessions are the gateway's live and parked sessions, parked first, without their calls and notices, for the
	// Sessions page of all hosts. An older gateway gives none.
	Sessions []HostSession `json:"sessions,omitempty"`
	// KindDetails are the gateway's kinds as GET /api/v1/kinds gives them, for the Kinds and Views pages of all
	// hosts. An older gateway gives none.
	KindDetails []gateway.KindInfo `json:"kindDetails,omitempty"`
}

// HostSession is a session of a host, with the memory that its servers use now, in bytes.
type HostSession struct {
	gateway.SessionInfo
	Memory int64 `json:"memory"`
}

// hubAuth is, on a peer, the hub that may call this portal.
type hubAuth struct {
	addr netip.Addr
	// bearer is the whole Authorization header that the hub sends: "Bearer " and the token.
	bearer []byte
}

// peer is, on the hub, a gateway whose portal the hub shows. Its name, address and token file never change: a change
// of the host makes a new peer.
type peer struct {
	name string
	base *url.URL
	// token is the token of a peer of portal.peers in the Nix config, read at the start. tokenFile names the token
	// file of a host added in the portal, which the hub reads each time it calls the host.
	token     []byte
	tokenFile string
	proxy     *httputil.ReverseProxy
	// nix is true for a peer of portal.peers in the Nix config. The others were added in the portal.
	nix bool
	// prefix is the path of the peer's MCP addresses at the edge: portal.peers.<name>.prefix, or "/<name>". The hub
	// takes it from its own config, never from the mcpBase that the peer reports: a peer runs hostile samples, and
	// could else claim any path behind the edge for the scopes that hold its projects.
	prefix string

	mu      sync.Mutex
	info    HostInfo
	contact time.Time
	err     string
	// badToken is true when err is a problem of the token file, not of the peer.
	badToken bool
	// next is when to read the peer again, and wait the time after a failed read.
	next time.Time
	wait time.Duration
}

// hubOf reads the hub and peer settings of the portal's config, and the hosts added in the portal.
func (p *Portal) hubOf(ctx context.Context, cfg *gateway.PortalListener) error {
	if h := cfg.Hub; h != nil {
		token, err := gateway.ReadSecret(h.TokenFile, "portal hub token")
		if err != nil {
			return err
		}
		addr, err := netip.ParseAddr(h.Address)
		if err != nil {
			return fmt.Errorf("portal hub: %w", err)
		}
		p.hub = &hubAuth{addr: addr.Unmap(), bearer: append([]byte("Bearer "), token...)}
	}
	peers := map[string]*peer{}
	for name, c := range cfg.Peers {
		token, err := gateway.ReadSecret(c.TokenFile, "portal peer "+name+" token")
		if err != nil {
			return err
		}
		peers[name] = p.newPeer(name, c.URL, "", token)
		if c.Prefix != "" {
			peers[name].prefix = c.Prefix
		}
	}
	p.hosts = hostBook{tokens: tokenFolder{dir: cfg.HostTokenDir, uid: p.opt.UID()}, wake: make(chan struct{}, 1)}
	// A peer shows only itself, unless Nix gives it peers too.
	p.hosts.open = cfg.Hub == nil || len(cfg.Peers) > 0
	if p.hosts.open {
		if err := p.loadHosts(ctx, peers); err != nil {
			return err
		}
	}
	p.hosts.peers.Store(&peers)
	return nil
}

// newPeer makes a peer, with its proxy. A Nix peer has its token, and a host added in the portal its token file.
// The caller has checked the address with gateway.CheckPeerURL, so it parses.
func (p *Portal) newPeer(name, rawURL, tokenFile string, token []byte) *peer {
	base, _ := url.Parse(rawURL)
	pe := &peer{name: name, base: base, token: token, tokenFile: tokenFile, nix: tokenFile == "", prefix: "/" + name}
	pe.proxy = &httputil.ReverseProxy{
		// The proxy sends each write of the event stream to the browser at once, as it does for any stream.
		Rewrite:        func(r *httputil.ProxyRequest) { p.toPeer(pe, r) },
		ErrorHandler:   func(w http.ResponseWriter, r *http.Request, err error) { p.peerDown(w, r, pe, err) },
		ModifyResponse: func(resp *http.Response) error { return p.fromPeer(pe, resp) },
	}
	return pe
}

// tokenOf gives the token that the hub sends to a peer. For a host added in the portal, it reads the token file.
func (p *Portal) tokenOf(pe *peer) ([]byte, error) {
	if pe.nix {
		return pe.token, nil
	}
	return p.hosts.tokens.read(pe.tokenFile)
}

type peerTokenKey struct{}

// passToPeer passes a request on to a peer with the peer's token. Without a good token file, it answers with the
// problem and passes nothing on. mayPass keeps what the hub serves or refuses itself.
func (p *Portal) passToPeer(w http.ResponseWriter, r *http.Request, pe *peer) {
	if !p.mayPass(w, r, pe) {
		return
	}
	token, err := p.tokenOf(pe)
	if err != nil {
		pe.tokenFailed(err)
		p.render(w, r, http.StatusBadGateway, "notfound", "No token", "hosts",
			fmt.Sprintf("The hub cannot call host %s. Fix its token file on the hub: %s.", pe.name, problemText(err)))
		return
	}
	pe.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), peerTokenKey{}, token)))
}

// peers gives the hub's peers now. The map never changes: a change of the hosts makes a new one.
func (p *Portal) peers() map[string]*peer {
	if m := p.hosts.peers.Load(); m != nil {
		return *m
	}
	return nil
}

// fromHub reports whether a request comes from the hub's address, and whether it carries the hub's token.
func (p *Portal) fromHub(r *http.Request) (fromAddr, ok bool) {
	if p.hub == nil {
		return false, false
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	a, err := netip.ParseAddr(host)
	if err != nil || a.Unmap() != p.hub.addr {
		return false, false
	}
	return true, subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), p.hub.bearer) == 1
}

// hostsOf gives, on the hub, the hub's host and every peer, sorted, with the hub first.
func (p *Portal) hostsOf() []string {
	return append([]string{p.cfg.Host}, slices.Sorted(maps.Keys(p.peers()))...)
}

// toPeer passes a request on to a peer, with the hub's token and the hub's hosts. The owner's name stays in its
// header, which ServeHTTP checked. The Host header stays the edge's, so that the peer's check of the Origin passes.
// The edge's cookies, such as its sign-in, stay on the hub: a peer needs none, and one that runs hostile samples
// must not get the owner's sign-in.
func (p *Portal) toPeer(pe *peer, r *httputil.ProxyRequest) {
	r.SetURL(pe.base)
	r.Out.Host = r.In.Host
	r.Out.Header.Del("Cookie")
	token, _ := r.In.Context().Value(peerTokenKey{}).([]byte)
	r.Out.Header.Set("Authorization", "Bearer "+string(token))
	r.Out.Header.Set(HeaderHub, p.cfg.Host)
	r.Out.Header.Set(HeaderHosts, strings.Join(p.hostsOf(), ","))
	r.Out.Header.Set(HeaderPage, "data")
}

// peerDown answers when a peer does not answer a request that the hub passed on, or gives an answer that the hub
// refuses.
func (p *Portal) peerDown(w http.ResponseWriter, r *http.Request, pe *peer, err error) {
	if refused := (refusedAnswerError{}); errors.As(err, &refused) {
		p.opt.Log.Warn("portal hub: refused an answer of a peer", "host", logtext.Clean(pe.name), "path", logtext.Clean(r.URL.Path), "reason", logtext.Clean(refused.why))
		p.render(w, r, http.StatusBadGateway, "notfound", "Refused", "hosts",
			fmt.Sprintf("Host %s gave an answer that the hub does not pass on: %s.", pe.name, refused.why))
		return
	}
	pe.failed(p.opt.Now(), err)
	p.render(w, r, http.StatusBadGateway, "notfound", "Unreachable", "hosts",
		fmt.Sprintf("Host %s does not answer. Its sessions go on running. Try again later, or check the gateway on that host.", pe.name))
}

// peerOf gives the peer that a path is under, or nil.
func (p *Portal) peerOf(path string) *peer {
	first, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	return p.peers()[first]
}

// hubView is what a page shows of the hub: the hub's host, and the hosts for the host switch. Both are empty when
// the portal has no hub.
type hubView struct {
	Hub   string
	Hosts []string
}

type hubKey struct{}

// hubFromRequest gives the hub view of a request. On the hub, it is the hub's own. On a peer, it is the hub's
// headers, which only a request with the hub's token keeps. A portal that is not a peer is a hub, even with no
// peers yet, so that its owner can add one.
func (p *Portal) hubFromRequest(r *http.Request, viaHub bool) hubView {
	if p.hosts.open {
		return hubView{Hub: p.cfg.Host, Hosts: p.hostsOf()}
	}
	if !viaHub {
		return hubView{}
	}
	hub := r.Header.Get(HeaderHub)
	if !names.Valid(hub) {
		return hubView{}
	}
	var hosts []string
	for h := range strings.SplitSeq(r.Header.Get(HeaderHosts), ",") {
		if names.Valid(h) {
			hosts = append(hosts, h)
		}
	}
	return hubView{Hub: hub, Hosts: hosts}
}

func hubOfContext(ctx context.Context) hubView {
	h, _ := ctx.Value(hubKey{}).(hubView)
	return h
}

// RunPeers reads each peer until ctx ends. A new or changed host is read at once. It returns at once when the
// portal is a peer with no peers of its own.
func (p *Portal) RunPeers(ctx context.Context) {
	if !p.hosts.open {
		return
	}
	t := time.NewTicker(peerEvery)
	defer t.Stop()
	for {
		p.PollPeers(ctx)
		p.flushScopes(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-p.hosts.wake:
		}
	}
}

// PollPeers reads each peer that is due, at the same time, once. RunPeers calls it on its own.
func (p *Portal) PollPeers(ctx context.Context) {
	var wg sync.WaitGroup
	now := p.opt.Now()
	for _, pe := range p.peers() {
		if pe.due(now) {
			wg.Go(func() { p.poll(ctx, pe) })
		}
	}
	wg.Wait()
}

func (p *Portal) poll(ctx context.Context, pe *peer) {
	ctx, cancel := context.WithTimeout(ctx, peerTimeout)
	defer cancel()
	token, err := p.tokenOf(pe)
	if err != nil {
		pe.tokenFailed(err)
		return
	}
	asked := p.opt.Now()
	info, err := p.readPeer(ctx, pe, token)
	if err != nil {
		pe.failed(p.opt.Now(), err)
		return
	}
	pe.mu.Lock()
	reported := mcpPrefix(info.MCPBase, pe.name)
	if info.MCPBase != "" && reported != pe.prefix && mcpPrefix(pe.info.MCPBase, pe.name) != reported {
		p.opt.Log.Warn("portal hub: a peer reports another edge path than the hub's config; the hub keeps its own",
			"host", logtext.Clean(pe.name), "reported", logtext.Clean(reported), "kept", pe.prefix)
	}
	pe.info, pe.contact, pe.err, pe.badToken, pe.wait, pe.next = info, p.opt.Now(), "", false, 0, time.Time{}
	pe.mu.Unlock()
	if p.scopes != nil && info.Projects != nil {
		p.pruneHost(ctx, pe.name, info.Projects, asked)
		p.sendHeld(ctx, pe, token)
	}
}

func (p *Portal) readPeer(ctx context.Context, pe *peer, token []byte) (HostInfo, error) {
	var info HostInfo
	err := p.callPeerWith(ctx, pe, token, hubUser, http.MethodGet, "/api/v1/host", nil, &info, http.StatusOK)
	return info, err
}

// due reports whether the peer should be read now.
func (pe *peer) due(now time.Time) bool {
	pe.mu.Lock()
	defer pe.mu.Unlock()
	return !now.Before(pe.next)
}

// failed keeps the error of a read, and waits longer before the next: twice as long each time, up to peerBackoff.
func (pe *peer) failed(now time.Time, err error) {
	pe.mu.Lock()
	defer pe.mu.Unlock()
	pe.err, pe.badToken = err.Error(), false
	pe.wait = min(max(2*pe.wait, peerEvery), peerBackoff)
	pe.next = now.Add(pe.wait)
}

// tokenFailed keeps the problem of the peer's token file. The hub does not wait longer, as it does for a peer that
// does not answer: it reads the file again at the next read, so a fixed file shows at once.
func (pe *peer) tokenFailed(err error) {
	pe.mu.Lock()
	defer pe.mu.Unlock()
	pe.err, pe.badToken = problemText(err), true
}

// hostInfo is this gateway's own row of the Hosts page.
func (p *Portal) hostInfo(ctx context.Context) HostInfo {
	d := p.srv.Drained("")
	ready := p.srv.Ready()
	info := HostInfo{
		VersionInfo: p.versionInfo(), Budget: p.budget, Cores: runtime.NumCPU(),
		Draining: d.Draining, Live: d.Live, Parked: d.Parked, Ready: &ready, Runners: p.srv.Runners(),
		MCPBase: p.cfg.MCPBase, Projects: p.hostProjects(ctx), Scopes: p.srv.HeldScopes(),
	}
	info.KindDetails = p.srv.Kinds()
	for _, k := range info.KindDetails {
		info.Kinds = append(info.Kinds, k.Name)
	}
	for _, pr := range p.srv.Projects() {
		info.Max += pr.MaxSessions
	}
	for _, u := range p.srv.Use() {
		info.Memory += u.Memory
		info.CPU += u.CPU
	}
	info.Sessions = p.hostSessions()
	return info
}

func (p *Portal) versionInfo() VersionInfo {
	caps := map[string]bool{}
	for _, k := range p.srv.Kinds() {
		for _, c := range k.Capabilities {
			caps[c] = true
		}
	}
	return VersionInfo{Host: p.cfg.Host, Version: p.opt.Version, Capabilities: slices.Sorted(maps.Keys(caps))}
}

func (p *Portal) apiVersion(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, p.versionInfo())
}

func (p *Portal) apiHost(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, p.hostInfo(r.Context()))
}

// hostRow is a row of the Hosts page.
type hostRow struct {
	Name    string
	Address string
	Info    HostInfo
	// Self is the hub's own row. Known is true once the peer has answered, and Contact is when it last did.
	Self    bool
	Known   bool
	Contact time.Time
	// Down is the error of the last read, when the peer did not answer it. BadToken is true when Down is a problem
	// of the host's token file on the hub.
	Down     string
	BadToken bool
	// Older is true when the peer's gateway is older than the hub's. Other is the name that the peer gives itself,
	// when it is not the name in the hub's config.
	Older bool
	Other string
	// Nix is true for a peer of the Nix config. The owner can change only the other peers in the portal.
	Nix bool
	// URL is the peer's address as the owner gave it, and TokenFile the name of its token file.
	URL, TokenFile string
}

func (p *Portal) hostRows(ctx context.Context) []hostRow {
	peers := p.peers()
	rows := make([]hostRow, 1, 1+len(peers))
	rows[0] = hostRow{Name: p.cfg.Host, Info: p.hostInfo(ctx), Self: true, Known: true, Nix: true}
	for _, name := range slices.Sorted(maps.Keys(peers)) {
		pe := peers[name]
		pe.mu.Lock()
		row := hostRow{
			Name: name, Address: pe.base.Host, Info: pe.info, Known: !pe.contact.IsZero(), Contact: pe.contact, Down: pe.err,
			Nix: pe.nix, URL: pe.base.String(), TokenFile: pe.tokenFile, BadToken: pe.badToken,
		}
		pe.mu.Unlock()
		row.Older = row.Known && older(row.Info.Version, p.opt.Version)
		if row.Known && row.Info.Host != name {
			row.Other = row.Info.Host
		}
		rows = append(rows, row)
	}
	return rows
}

// older reports whether version a is older than b. A version that is not MAJOR.MINOR.PATCH is never older.
func older(a, b string) bool {
	pa, okA := semver(a)
	pb, okB := semver(b)
	return okA && okB && slices.Compare(pa, pb) < 0
}

func semver(v string) ([]int, bool) {
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if len(parts) != 3 {
		return nil, false
	}
	out := make([]int, 3)
	for i, s := range parts {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return nil, false
		}
		out[i] = n
	}
	return out, true
}

// hostNeeds are the overview's items for the peers: one that does not answer, and one with parked sessions.
func (p *Portal) hostNeeds(ctx context.Context) []need {
	if len(p.peers()) == 0 {
		return nil
	}
	var needs []need
	for _, row := range p.hostRows(ctx) {
		switch {
		case row.Self:
		case row.BadToken:
			needs = append(needs, need{
				Tone: "danger", Label: "Token file", Title: "The hub cannot call host " + row.Name,
				Text: "Fix its token file on the hub: " + row.Down + ".", Link: "/hosts", LinkText: "Hosts", Since: row.Contact,
			})
		case row.Down != "":
			needs = append(needs, need{
				Tone: "warn", Label: "Unreachable", Title: "Host " + row.Name + " does not answer",
				Text: "Its sessions go on running. The Hosts page shows its last known values.", Link: "/hosts", LinkText: "Hosts", Since: row.Contact,
			})
		case row.Info.Parked > 0:
			needs = append(needs, need{
				Tone: "warn", Label: "Parked", Title: fmt.Sprintf("Host %s: %d parked sessions", row.Name, row.Info.Parked),
				Text: "The work is kept.", Link: "/" + row.Name + "/sessions?state=parked", LinkText: "Open sessions",
			})
		}
	}
	return needs
}

func (p *Portal) hubRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/v1/version", p.apiVersion)
	m.HandleFunc("GET /api/v1/host", p.apiHost)
	if p.hosts.open {
		p.hostRoutes(m)
	}
	if p.hub != nil {
		m.HandleFunc("PUT /api/v1/scopes/held", p.apiSetHeld)
	}
}

// A peer must not run its own script on the portal's origin (docs/design.md, section 12.7): a peer that runs hostile
// samples or web pages could then call the hub's API as the owner. Every host runs the same binary, so the pages need
// no script of a peer. The hub serves /static itself, serves a display's page and files from its own view.web, and
// passes on only the answers whose type cannot run: a page under the hub's policy, JSON, the event stream, text,
// images and downloads.

// refusedAnswerError is a peer's answer that the hub does not pass on.
type refusedAnswerError struct{ why string }

func (e refusedAnswerError) Error() string { return e.why }

// peerHeaders are the headers of a peer's answer that the hub passes on. The hub sets the security headers itself,
// and a peer sets no cookie, CORS, cache clearing, reporting or service worker scope on the portal's origin.
var peerHeaders = []string{
	"Accept-Ranges", "Cache-Control", "Content-Disposition", "Content-Encoding", "Content-Length", "Content-Range",
	"Content-Type", "Date", "ETag", "Last-Modified", "Location", "Retry-After", "Vary", "X-Accel-Buffering",
}

// socketHeaders are the headers of a peer's switch to a display's WebSocket that the hub passes on.
var socketHeaders = []string{"Connection", "Date", "Sec-WebSocket-Accept", "Sec-WebSocket-Extensions", "Sec-WebSocket-Protocol", "Upgrade"}

// inertCSP is the policy of each answer of a peer that is not a page: a document of it, such as an SVG opened on its
// own, runs no script, loads nothing and has an origin of its own.
const inertCSP = "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'none'; base-uri 'none'; sandbox"

// inertTypes are the types of a peer's answer that the hub passes on, other than a page and a download. With nosniff,
// a browser runs none of them as a script or a style.
var inertTypes = map[string]bool{
	"application/json": true, "text/event-stream": true, "text/plain": true,
	"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true, "image/svg+xml": true,
}

// fromPeer checks a peer's answer and sets the hub's own security headers on it. It refuses an answer of a type that
// a browser could run, and a redirect out of the portal.
func (p *Portal) fromPeer(pe *peer, resp *http.Response) error {
	keep := peerHeaders
	if resp.StatusCode == http.StatusSwitchingProtocols {
		keep = socketHeaders
	}
	h := make(http.Header, len(keep)+4)
	for _, k := range keep {
		if v := resp.Header.Values(k); len(v) > 0 {
			h[k] = v
		}
	}
	resp.Header = h
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return nil
	}
	if loc := h.Get("Location"); loc != "" && !localPath(loc) {
		return refusedAnswerError{"a redirect to another site"}
	}
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Content-Security-Policy", inertCSP)
	ctype := h.Get("Content-Type")
	media, _, err := mime.ParseMediaType(ctype)
	switch {
	case ctype == "" && (resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified || resp.ContentLength == 0):
		return nil
	case ctype == "" || err == nil && media == "application/octet-stream":
		// A download: the browser saves it and shows nothing.
		h.Set("Content-Type", "application/octet-stream")
		if d := h.Get("Content-Disposition"); !strings.HasPrefix(strings.ToLower(d), "attachment") {
			h.Set("Content-Disposition", "attachment")
		}
		return nil
	case err != nil:
		return refusedAnswerError{"an answer of no valid type"}
	case media == pageType:
		h.Set("Content-Security-Policy", pageCSP(p.peerFrames(pe)))
		return p.renderPeerPage(resp)
	case !inertTypes[media]:
		return refusedAnswerError{"an answer of the type " + media}
	}
	// One type: a browser could read a second one.
	h.Set("Content-Type", ctype)
	return nil
}

// localPath reports whether a redirect's address is a path of the portal's origin.
func localPath(loc string) bool {
	u, err := url.Parse(loc)
	return err == nil && u.Scheme == "" && u.Host == "" && strings.HasPrefix(loc, "/") &&
		!strings.HasPrefix(loc, "//") && !strings.HasPrefix(loc, `/\`)
}

// safeOrigin is an origin that may stand in a Content-Security-Policy: a scheme, a host name or address, and a port.
var safeOrigin = regexp.MustCompile(`^https?://[A-Za-z0-9.-]+(:[0-9]{1,5})?$`)

// peerFrames gives the origins that a page of a peer may frame: the hub's own, and the views of the peer's kinds as
// it last told them. The peer chooses these, so each must be a plain origin, and a sidecar display is the portal's.
func (p *Portal) peerFrames(pe *peer) []string {
	frames := slices.Clone(p.frames)
	pe.mu.Lock()
	kinds := pe.info.KindDetails
	pe.mu.Unlock()
	for _, k := range kinds {
		v := k.View
		if v == nil || v.Type != gateway.ViewVNC {
			continue
		}
		o := "'self'"
		if v.Sidecar == "" {
			u, err := url.Parse(v.SessionURL("p", "s"))
			if err != nil || !safeOrigin.MatchString(u.Scheme+"://"+u.Host) {
				continue
			}
			o = u.Scheme + "://" + u.Host
		}
		frames = append(frames, o)
	}
	slices.Sort(frames)
	return slices.Compact(frames)
}

// mayPass keeps the requests under a peer that the hub answers itself: a static file, which only the hub serves, and
// the files of a peer's display, which the hub serves from its own view.web. It refuses a WebSocket other than a
// display's, and one from another site. It reports whether the request may go on to the peer.
func (p *Portal) mayPass(w http.ResponseWriter, r *http.Request, pe *peer) bool {
	if rest := path.Clean(strings.TrimPrefix(r.URL.Path, "/"+pe.name)); rest == "/static" || strings.HasPrefix(rest, "/static/") {
		p.notFound(w, r)
		return false
	}
	kind, file, display := displayOf(strings.TrimPrefix(r.URL.EscapedPath(), "/"+pe.name))
	socket := display && file == "websockify"
	switch {
	case r.Header.Get("Upgrade") != "" && !socket:
		http.Error(w, "Refused: the hub passes on only the WebSocket of a display.", http.StatusBadRequest)
		return false
	case socket:
		if origin := r.Header.Get("Origin"); origin == "" || sameSite(r, origin) != nil {
			http.Error(w, "Refused: a WebSocket to a display needs the Origin of the portal's page.", http.StatusForbidden)
			return false
		}
		return true
	case display:
		p.peerDisplayFile(w, r, pe, kind, file)
		return false
	}
	return true
}

// displayOf splits an escaped path under a peer that names a file of a session's display:
// /views/<kind>/<session>/display/<file>. A render's images are under /views/<kind>/images.
func displayOf(rest string) (kind, file string, ok bool) {
	parts := strings.SplitN(strings.TrimPrefix(rest, "/"), "/", 5)
	if len(parts) < 5 || parts[0] != "views" || parts[2] == "images" || parts[3] != "display" {
		return "", "", false
	}
	return parts[1], parts[4], true
}

// peerDisplayFile serves a file of the display of a peer's session, from the view.web of the hub's own first kind
// with a sidecar display. The peer's display draws the same through any noVNC: only its WebSocket comes from the
// peer. A hub without such a folder shows none of a peer's displays.
func (p *Portal) peerDisplayFile(w http.ResponseWriter, r *http.Request, pe *peer, kind, file string) {
	pe.mu.Lock()
	known := slices.ContainsFunc(pe.info.KindDetails, func(k gateway.KindInfo) bool {
		return k.Name == kind && k.View != nil && k.View.Sidecar != ""
	})
	pe.mu.Unlock()
	if !known || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		p.notFoundView(w, r)
		return
	}
	web := p.cfg.ViewWeb
	if web == "" {
		kinds := p.srv.Kinds()
		if i := slices.IndexFunc(kinds, func(k gateway.KindInfo) bool { return k.View != nil && k.View.Web != "" }); i >= 0 {
			web = kinds[i].View.Web
		}
	}
	if web == "" {
		p.render(w, r, http.StatusNotFound, "notfound", "No display", "views",
			"The hub shows the display of host "+pe.name+" only with noVNC's files of its own. Set portal.viewWeb.")
		return
	}
	p.secure(w.Header())
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	p.displayFile(w, r, web, "/"+file)
}
