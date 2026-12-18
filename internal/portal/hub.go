package portal

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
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
func (p *Portal) hubOf(cfg *gateway.PortalListener) error {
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
	}
	p.hosts = hostBook{path: hostsPath(p.stateDir), tokens: tokenFolder{dir: cfg.HostTokenDir, uid: p.opt.UID()}, wake: make(chan struct{}, 1)}
	// A peer shows only itself, unless Nix gives it peers too.
	p.hosts.open = cfg.Hub == nil || len(cfg.Peers) > 0
	if p.hosts.open {
		if err := p.loadHosts(peers); err != nil {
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
	pe := &peer{name: name, base: base, token: token, tokenFile: tokenFile, nix: tokenFile == ""}
	pe.proxy = &httputil.ReverseProxy{
		// The proxy sends each write of the event stream to the browser at once, as it does for any stream.
		Rewrite:      func(r *httputil.ProxyRequest) { p.toPeer(pe, r) },
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) { p.peerDown(w, r, pe, err) },
		// A peer sets no cookie on the portal's origin, such as one in place of the edge's sign-in.
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			return nil
		},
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
// problem and passes nothing on.
func (p *Portal) passToPeer(w http.ResponseWriter, r *http.Request, pe *peer) {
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
}

// peerDown answers when a peer does not answer a request that the hub passed on.
func (p *Portal) peerDown(w http.ResponseWriter, r *http.Request, pe *peer, err error) {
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
	if !gateway.ValidName(hub) {
		return hubView{}
	}
	var hosts []string
	for h := range strings.SplitSeq(r.Header.Get(HeaderHosts), ",") {
		if gateway.ValidName(h) {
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
		p.flushScopes()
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
	pe.info, pe.contact, pe.err, pe.badToken, pe.wait, pe.next = info, p.opt.Now(), "", false, 0, time.Time{}
	pe.mu.Unlock()
	if p.scopes != nil && info.Projects != nil {
		p.pruneHost(pe.name, info.Projects, asked)
		p.sendHeld(ctx, pe, token)
	}
}

func (p *Portal) readPeer(ctx context.Context, pe *peer, token []byte) (HostInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pe.base.JoinPath("/api/v1/host").String(), nil)
	if err != nil {
		return HostInfo{}, err
	}
	req.Header.Set("Authorization", "Bearer "+string(token))
	req.Header.Set(HeaderUser, hubUser)
	req.Header.Set(HeaderHub, p.cfg.Host)
	resp, err := p.opt.Client.Do(req)
	if err != nil {
		return HostInfo{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return HostInfo{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var info HostInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&info); err != nil {
		return HostInfo{}, fmt.Errorf("the answer is not a host: %w", err)
	}
	return info, nil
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
func (p *Portal) hostInfo() HostInfo {
	d := p.srv.Drained("")
	ready := p.srv.Ready()
	info := HostInfo{
		VersionInfo: p.versionInfo(), Budget: p.budget, Cores: runtime.NumCPU(),
		Draining: d.Draining, Live: d.Live, Parked: d.Parked, Ready: &ready, Runners: p.srv.Runners(),
		MCPBase: p.cfg.MCPBase, Projects: p.hostProjects(), Scopes: p.srv.HeldScopes(),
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

func (p *Portal) apiHost(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, p.hostInfo())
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

func (p *Portal) hostRows() []hostRow {
	peers := p.peers()
	rows := make([]hostRow, 1, 1+len(peers))
	rows[0] = hostRow{Name: p.cfg.Host, Info: p.hostInfo(), Self: true, Known: true, Nix: true}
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
func (p *Portal) hostNeeds() []need {
	if len(p.peers()) == 0 {
		return nil
	}
	var needs []need
	for _, row := range p.hostRows() {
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
