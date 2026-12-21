package gateway

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/names"
)

// This file is the portal part of the config (docs/gateway.md, section 10).

// PortalListener is where the edge reaches the portal (docs/design.md, section 12.3).
type PortalListener struct {
	// Listen is the address, such as "127.0.0.1:8413". Only the edge may reach it.
	Listen string `json:"listen"`
	// TrustedProxies are the addresses or CIDR prefixes of the edge. Only they may call the portal, and the portal
	// takes the signed-in user from their X-Forwarded-User header.
	TrustedProxies []string `json:"trustedProxies"`
	// Host names this gateway in the portal's paths, such as "rea". The default is "local".
	Host string `json:"host,omitempty"`
	// MCPBase is the address that agents use for this gateway, such as "https://edge.example/rea". The portal shows
	// <MCPBase>/<project>/mcp.
	MCPBase string `json:"mcpBase,omitempty"`
	// PublicNames are the host names that browsers use for the portal at the edge, such as "portal.example". The
	// portal refuses a request for another name, except the name in MCPBase, localhost and an IP address.
	PublicNames []string `json:"publicNames,omitempty"`
	// SignOutURL is the edge's sign-out address.
	SignOutURL string `json:"signOutURL,omitempty"`
	// Hub, on a peer, is the gateway whose portal shows this one (docs/design.md, section 12.7).
	Hub *PortalHub `json:"hub,omitempty"`
	// Peers, on the hub, are the other gateways that its portal shows, by their host name.
	Peers map[string]PortalPeer `json:"peers,omitempty"`
	// HostTokenDir, on the hub, holds a token file for each host that the owner adds in the portal. It is an absolute
	// path outside the Nix store. The default is the folder host-tokens in the state folder.
	HostTokenDir string `json:"hostTokenDir,omitempty"`
	// Endpoints is where the Endpoints page reads its data (docs/design.md, section 12.5). Without it, there is no page.
	Endpoints *PortalEndpoints `json:"endpoints,omitempty"`
	// Profiles, on the hub, are the privileged servers outside Switchboard that a scope's key may also open, by name
	// (docs/design.md, section 12.3). Their paths stay here, so the portal cannot widen them.
	Profiles map[string]Profile `json:"profiles,omitempty"`
	// KeyHeader, on the hub, is the header of the edge's check request that carries the scope's key. The default
	// is Authorization.
	KeyHeader string `json:"keyHeader,omitempty"`
	// Identity, on the hub, lets the edge's check take an OAuth access token in place of a scope's key
	// (docs/design.md, section 12.3). Without it, the check takes keys only.
	Identity *PortalIdentity `json:"identity,omitempty"`
	// ViewWeb, on the hub, holds noVNC's files for the displays of the peers' sessions. The hub serves them itself,
	// so a peer runs no script on the portal's origin. Without it, the hub uses the view.web of its first kind.
	ViewWeb string `json:"viewWeb,omitempty"`
}

// Profile is a privileged server outside Switchboard that a scope can open.
type Profile struct {
	Description string `json:"description,omitempty"`
	// Paths are the edge's paths of the server. A path matches from its start, and * in it matches any characters,
	// / too. End a prefix with / so that it does not match a longer name.
	Paths []string `json:"paths"`
	// Web marks a server whose tools read untrusted content from the web.
	Web bool `json:"web,omitempty"`
	// Data marks a server whose tools reach the owner's private data.
	Data bool `json:"data,omitempty"`
}

// PortalIdentity is the identity provider whose access tokens the check takes.
type PortalIdentity struct {
	// Issuer is the issuer that a token must have, exactly as the provider writes it.
	Issuer string `json:"issuer"`
	// Audience is the OAuth client that a token must be for.
	Audience string `json:"audience"`
	// IntrospectionURL is the provider's token introspection endpoint (RFC 7662). The hub asks it about each token,
	// so the hub must reach it. It must answer without a client secret, as Kanidm's does.
	IntrospectionURL string `json:"introspectionUrl"`
	// Scope is the OAuth scope that a token must hold to reach Switchboard. The default is "sb". A token may also
	// hold one "<scope>:<name>" to ask for the Switchboard scope of that name.
	Scope string `json:"scope,omitempty"`
}

// PortalHub is the hub that may call a peer's portal for the owner.
type PortalHub struct {
	// Address is the hub's IP address. A request from it must carry the token.
	Address string `json:"address"`
	// TokenFile holds the token that the hub sends as a bearer token. It is not in the Nix store.
	TokenFile string `json:"tokenFile"`
}

// PortalPeer is a gateway that the hub's portal shows.
type PortalPeer struct {
	// URL is the address of the peer's portal listener, such as "http://192.0.2.14:8102".
	URL string `json:"url"`
	// TokenFile holds the token that the peer expects from the hub. It is not in the Nix store.
	TokenFile string `json:"tokenFile"`
	// Prefix is the path of the peer's MCP addresses at the edge, such as "/lab". The default is "/<name>". The
	// edge's check opens the paths of the peer's projects only under it, whatever mcpBase the peer reports.
	Prefix string `json:"prefix,omitempty"`
	// Kinds say what the peer's kinds read and hold, by kind, for the rule of scopes. The hub never takes this from
	// the peer. A kind that is not here can be in a scope, but not with anything that reads the web, holds the
	// owner's data or pushes to git.
	Kinds map[string]PeerKind `json:"kinds,omitempty"`
}

// PeerKind is what the hub's config says of a kind of a peer.
type PeerKind struct {
	// Web marks a kind whose servers read untrusted content from the web.
	Web bool `json:"web,omitempty"`
	// Data marks a kind that holds the owner's private data.
	Data bool `json:"data,omitempty"`
	// Pushes marks a kind that pushes to git through the relay.
	Pushes bool `json:"pushes,omitempty"`
}

// CheckPrefix checks the edge path of a peer: "/" and a clean path, with no "/" at the end.
func CheckPrefix(prefix string) error {
	if !strings.HasPrefix(prefix, "/") || len(prefix) < 2 || path.Clean(prefix) != prefix ||
		strings.ContainsAny(prefix, "*?#%\\ \t\n") {
		return errors.New("prefix must be a clean path that starts with / and does not end with /, such as /lab")
	}
	return nil
}

// ReadSecret reads a secret file, such as a token. It trims white space and needs at least 16 characters.
func ReadSecret(path, what string) ([]byte, error) {
	b, err := os.ReadFile(path) //nolint:gosec // The path is the owner's config.
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return CheckSecret(b, what)
}

// CheckSecret trims white space from a secret, such as a token, and needs at least 16 characters. Its error never
// holds the secret.
func CheckSecret(b []byte, what string) ([]byte, error) {
	secret := []byte(strings.TrimSpace(string(b)))
	if len(secret) < 16 {
		return nil, fmt.Errorf("%s: use at least 16 characters", what)
	}
	return secret, nil
}

// PortalEndpoints is the metrics store that the Endpoints page reads, with PromQL over HTTP.
type PortalEndpoints struct {
	// MetricsURL is the address of the metrics store's HTTP API, such as "http://192.0.2.20:9090".
	MetricsURL string `json:"metricsUrl"`
	// DashboardURL is the address of an endpoint's dashboard. "{target}" in it is the endpoint's target label.
	DashboardURL string `json:"dashboardUrl,omitempty"`
	// CallsQuery and ErrorsQuery are PromQL with one value for each target label: the calls and the errors of the
	// last hour. Without one, the page has no such column.
	CallsQuery  string `json:"callsQuery,omitempty"`
	ErrorsQuery string `json:"errorsQuery,omitempty"`
}

// Prefixes parses TrustedProxies.
func (p *PortalListener) Prefixes() ([]netip.Prefix, error) { return ParsePrefixes(p.TrustedProxies) }

// reservedHosts are the first parts of the portal's own paths, so a host cannot use them.
var reservedHosts = []string{"api", "static", "hosts", "endpoints", "scopes"}

// hostName is a host name at the edge, in lower case.
var hostName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

func (p *PortalListener) complete(stateDir string) error {
	if p.Listen == "" || len(p.TrustedProxies) == 0 {
		return errors.New("portal: listen and trustedProxies are required")
	}
	if _, err := p.Prefixes(); err != nil {
		return fmt.Errorf("portal: %w", err)
	}
	if p.Host == "" {
		p.Host = "local"
	}
	if !names.Valid(p.Host) || slices.Contains(reservedHosts, p.Host) {
		return fmt.Errorf("portal: host %q: use 1 to 63 of a-z, 0-9 and -, but not %s", p.Host, strings.Join(reservedHosts, " or "))
	}
	p.MCPBase = strings.TrimSuffix(p.MCPBase, "/")
	if i := slices.IndexFunc(p.PublicNames, func(name string) bool { return !hostName.MatchString(name) }); i >= 0 {
		return fmt.Errorf("portal: publicNames: %q is not a host name in lower case, without a scheme, port or path", p.PublicNames[i])
	}
	if p.HostTokenDir == "" {
		p.HostTokenDir = filepath.Join(stateDir, "host-tokens")
	}
	if !filepath.IsAbs(p.HostTokenDir) || strings.HasPrefix(filepath.Clean(p.HostTokenDir), "/nix/store/") {
		return fmt.Errorf("portal: hostTokenDir %q must be an absolute path outside the Nix store", p.HostTokenDir)
	}
	if p.ViewWeb != "" && !filepath.IsAbs(p.ViewWeb) {
		return fmt.Errorf("portal: viewWeb %q must be an absolute path", p.ViewWeb)
	}
	if e := p.Endpoints; e != nil {
		if !httpURL(e.MetricsURL) || (e.DashboardURL != "" && !httpURL(strings.ReplaceAll(e.DashboardURL, "{target}", "t"))) {
			return errors.New("portal: endpoints.metricsUrl and endpoints.dashboardUrl must be http or https addresses")
		}
		e.MetricsURL = strings.TrimSuffix(e.MetricsURL, "/")
	}
	if err := p.checkProfiles(); err != nil {
		return err
	}
	if err := p.checkIdentity(); err != nil {
		return err
	}
	return p.checkHub()
}

// checkProfiles checks the profiles and the key header.
func (p *PortalListener) checkProfiles() error {
	for name, pr := range p.Profiles {
		if !names.Valid(name) {
			return fmt.Errorf("portal: profile %q: use 1 to 63 of a-z, 0-9 and -", name)
		}
		if len(pr.Paths) == 0 {
			return fmt.Errorf("portal: profile %s: give at least one path", name)
		}
		for _, path := range pr.Paths {
			if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#") {
				return fmt.Errorf("portal: profile %s: path %q must start with / and hold no query", name, path)
			}
		}
	}
	if p.KeyHeader == "" {
		p.KeyHeader = "Authorization"
	}
	if strings.ContainsFunc(p.KeyHeader, func(c rune) bool { return c <= ' ' || c >= 0x7f || strings.ContainsRune("()<>@,;:\\\"/[]?={}", c) }) {
		return fmt.Errorf("portal: keyHeader %q is not a header name", p.KeyHeader)
	}
	return nil
}

// checkIdentity checks the identity part, and sets its default scope.
func (p *PortalListener) checkIdentity() error {
	id := p.Identity
	if id == nil {
		return nil
	}
	if id.Issuer == "" || id.Audience == "" {
		return errors.New("portal: identity needs the issuer and the audience of the tokens")
	}
	if !tokenURL(id.IntrospectionURL) {
		return errors.New("portal: identity.introspectionUrl must be an https address, or http on a loopback address")
	}
	if id.Scope == "" {
		id.Scope = "sb"
	}
	if strings.ContainsFunc(id.Scope, func(c rune) bool { return c <= ' ' || c >= 0x7f || c == '"' || c == '\\' || c == ':' }) {
		return fmt.Errorf("portal: identity.scope %q is not an OAuth scope without a colon", id.Scope)
	}
	return nil
}

// tokenURL reports whether an address may get a user's token: only over TLS, or on this host.
func tokenURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	return u.Scheme == "https" || (u.Scheme == "http" && ip.IsLoopback())
}

// checkHub checks the hub of a peer and the peers of a hub (docs/design.md, section 12.7).
func (p *PortalListener) checkHub() error {
	if h := p.Hub; h != nil {
		if _, err := netip.ParseAddr(h.Address); err != nil || !filepath.IsAbs(h.TokenFile) {
			return errors.New("portal: hub needs an IP address and an absolute tokenFile")
		}
	}
	for name, peer := range p.Peers {
		if err := CheckPeerName(name, p.Host); err != nil {
			return fmt.Errorf("portal: peer %q: %w", name, err)
		}
		if err := peer.check(); err != nil {
			return fmt.Errorf("portal: peer %s: %w", name, err)
		}
	}
	return nil
}

// check checks a peer of the config, other than its name.
func (peer *PortalPeer) check() error {
	if err := CheckPeerURL(peer.URL); err != nil {
		return err
	}
	if !filepath.IsAbs(peer.TokenFile) {
		return errors.New("an absolute tokenFile is required")
	}
	if peer.Prefix != "" {
		if err := CheckPrefix(peer.Prefix); err != nil {
			return err
		}
	}
	for kind, k := range peer.Kinds {
		if !names.Valid(kind) {
			return fmt.Errorf("kind %q: use 1 to 63 of a-z, 0-9 and -", kind)
		}
		if k.Web && (k.Data || k.Pushes) {
			return fmt.Errorf("kind %s: a kind cannot be web and also have data or pushes", kind)
		}
	}
	return nil
}

// CheckPeerName checks the name of a peer on the hub whose own host is self. The name is a path's first part, so it
// is a valid name, not the hub's own and not a path of the portal.
func CheckPeerName(name, self string) error {
	if !names.Valid(name) || slices.Contains(reservedHosts, name) || name == self {
		return fmt.Errorf("use a host name of 1 to 63 of a-z, 0-9 and -, not this host's own, and not %s", strings.Join(reservedHosts, " or "))
	}
	return nil
}

// CheckPeerURL checks the address of a peer's portal: http or https, with a host, and no user, path or query. The
// error does not repeat the address, which may hold a secret by mistake.
func CheckPeerURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("url must be http or https with a host, and no user, path or query")
	}
	return nil
}
