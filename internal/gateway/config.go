package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/units"
)

// Defaults of the config (docs/design.md, sections 5.4 and 12.8).
const (
	DefaultIdleTimeout = 30 * time.Minute
	DefaultCallTimeout = time.Hour
	DefaultStopGrace   = 10 * time.Second
	DefaultMaxBody     = 4 << 20
	DefaultMaxSessions = 3
	// DefaultEvictAfterIdle is how long a session must be idle before a new session may end it (section 11.2).
	DefaultEvictAfterIdle = 5 * time.Minute
)

// Config is the gateway's config file, written by the NixOS module (docs/gateway.md). It holds setup only.
// Projects are user data in the state folder (docs/design.md, section 14a).
type Config struct {
	// Listen is the address of the MCP listener, such as "127.0.0.1:8411".
	Listen string `json:"listen"`
	// TrustedProxies are the addresses or CIDR prefixes of the edge in front of the MCP listener. From them, the
	// X-MCP-Client header names the client (docs/design.md, section 12.3). Other requests cannot set the name.
	TrustedProxies []string `json:"trustedProxies,omitempty"`
	// MaxSessionsPerClient is the number of live sessions that one client may hold across all projects. Only a
	// client that the edge named with X-MCP-Client counts. Zero means no limit.
	MaxSessionsPerClient int `json:"maxSessionsPerClient,omitempty"`
	// StateDir holds projects, sessions and the store. It must survive a reboot (docs/design.md, section 5.7).
	StateDir string `json:"stateDir"`
	// AllowedOrigins lists the browser origins that may call the gateway. A request without an Origin header is
	// always allowed: agents send none.
	AllowedOrigins []string `json:"allowedOrigins,omitempty"`
	// MaxBody is the largest request body in bytes.
	MaxBody int64 `json:"maxBody,omitempty"`
	// Git is the git executable. Empty means "git" from PATH.
	Git string `json:"git,omitempty"`
	// Kinds are the kinds of server that this gateway runs, by name.
	Kinds map[string]Kind `json:"kinds"`
	// Relay is the listener for the relay (docs/design.md, section 8.4). Without it, no kind may use the relay
	// capability.
	Relay *RelayListener `json:"relay,omitempty"`
	// Runner, when set, starts each server as a systemd unit through the runner (docs/design.md, section 6.5).
	Runner *RunnerClient `json:"runner,omitempty"`
	// Portal is the owner's web portal (docs/portal.md). Without it, there is no portal.
	Portal *PortalListener `json:"portal,omitempty"`
	// MemoryBudget is the memory, in bytes, that the sessions of all kinds may reserve together. Zero means no
	// memory admission (docs/design.md, section 11.1).
	MemoryBudget int64 `json:"memoryBudget,omitempty"`
	// Samples are the limits of the sample store (docs/design.md, section 10.3). Zero means the default.
	Samples SampleLimits `json:"samples,omitzero"`
	// ParkedRetention is how long a parked session keeps its work before the gateway deletes it. Unset means
	// DefaultParkedRetention. Zero keeps each parked session until the owner discards it.
	ParkedRetention *Duration `json:"parkedRetention,omitempty"`
}

// DefaultParkedRetention is the default Config.ParkedRetention: a week (docs/design.md, section 17, question 20).
const DefaultParkedRetention = 7 * 24 * time.Hour

// parkedRetention gives ParkedRetention, or the default when it is unset.
func (c *Config) parkedRetention() time.Duration {
	if c.ParkedRetention == nil {
		return DefaultParkedRetention
	}
	return time.Duration(*c.ParkedRetention)
}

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
	// SignOutURL is the edge's sign-out address.
	SignOutURL string `json:"signOutURL,omitempty"`
	// Hub, on a peer, is the gateway whose portal shows this one (docs/design.md, section 12.7).
	Hub *PortalHub `json:"hub,omitempty"`
	// Peers, on the hub, are the other gateways that its portal shows, by their host name.
	Peers map[string]PortalPeer `json:"peers,omitempty"`
	// Endpoints is where the Endpoints page reads its data (docs/design.md, section 12.5). Without it, there is no page.
	Endpoints *PortalEndpoints `json:"endpoints,omitempty"`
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
}

// ReadSecret reads a secret file, such as a token. It trims white space and needs at least 16 characters.
func ReadSecret(path, what string) ([]byte, error) {
	b, err := os.ReadFile(path) //nolint:gosec // The path is the owner's config.
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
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

// SampleLimits are the limits of the sample store, in bytes.
type SampleLimits struct {
	// MaxFile is the largest sample. The default is 1 GiB.
	MaxFile int64 `json:"maxFile,omitempty"`
	// Quota is the most that one project's samples may take, each blob counted once. The default is 50 GiB.
	Quota int64 `json:"quota,omitempty"`
}

// RelayListener is where the relay reaches the gateway.
type RelayListener struct {
	// Listen is the address, such as "10.0.0.5:8412". Only the relay's host may reach it.
	Listen string `json:"listen"`
	// SecretFile holds the shared secret that the relay sends as a bearer token. It is not in the Nix store.
	SecretFile string `json:"secretFile"`
}

// RunnerClient is where the gateway reaches the runner.
type RunnerClient struct {
	// Socket is the runner's unix socket.
	Socket string `json:"socket"`
}

// Kind is one kind of server and the capabilities it uses (docs/design.md, sections 3 and 14c).
type Kind struct {
	Capabilities []string `json:"capabilities,omitempty"`
	// Workspace is "scratch" or "git". It needs the workspace capability.
	Workspace string `json:"workspace,omitempty"`
	// Projects is true when projects of this kind are added as data. When false, the kind is one endpoint, at
	// /<kind>/mcp.
	Projects bool          `json:"projects,omitempty"`
	Server   ServerCommand `json:"server"`
	// Limits are the defaults and the upper limits for each project of the kind.
	IdleTimeout Duration `json:"idleTimeout,omitempty"`
	CallTimeout Duration `json:"callTimeout,omitempty"`
	StopGrace   Duration `json:"stopGrace,omitempty"`
	MaxSessions int      `json:"maxSessions,omitempty"`
	// EvictAfterIdle is how long a session must be idle before a new session at the cap may end it.
	EvictAfterIdle Duration `json:"evictAfterIdle,omitempty"`
	// MemoryReserve is the memory, in bytes, that each session of the kind reserves against MemoryBudget.
	MemoryReserve int64 `json:"memoryReserve,omitempty"`
	// Units says how the units capability finds units and checks claims (docs/design.md, section 9).
	Units *UnitsConfig `json:"units,omitempty"`
	// Shared says which units are shared state and which units need them (docs/design.md, section 9.3). It needs the
	// shared capability.
	Shared *SharedConfig `json:"shared,omitempty"`
	// Cache says how to build the analysis cache of a sample (docs/design.md, section 10.4). It needs the cache
	// capability.
	Cache *CacheConfig `json:"cache,omitempty"`
	// Records says which tool calls become records, for the records reducer (docs/design.md, section 14d). It needs
	// the records capability.
	Records *RecordsConfig `json:"records,omitempty"`
	// Sidecars are more processes for each session, by name. They start before the server and stop after it
	// (docs/design.md, section 14c). They need the sidecars capability.
	Sidecars map[string]SidecarConfig `json:"sidecars,omitempty"`
	// View is what the portal shows of the kind's servers (docs/design.md, section 12.6). It needs the view
	// capability.
	View *ViewConfig `json:"view,omitempty"`
}

// SidecarConfig is how to start one sidecar. Its command, arguments and env values may hold the templates of
// ServerCommand, and {sidecar.<name>.socket} of each sidecar.
type SidecarConfig struct {
	// Command is the sidecar's absolute path, then its arguments.
	Command []string `json:"command"`
	// Env is the whole environment of the sidecar.
	Env map[string]string `json:"env,omitempty"`
	// Ready is "socket" (the default): the server starts when the sidecar takes a connection on its socket. With
	// "start", the server starts as soon as the sidecar has started.
	Ready string `json:"ready,omitempty"`
	// StartTimeout bounds the wait for the socket. The default is 60 s.
	StartTimeout Duration `json:"startTimeout,omitempty"`
}

// DefaultSidecarStartTimeout is the default SidecarConfig.StartTimeout.
const DefaultSidecarStartTimeout = 60 * time.Second

// maxSocketPath is the longest path of a unix socket on Linux, without its final zero byte.
const maxSocketPath = 107

// sessionIDLen is the length of a session id: 128 bits in base32.
const sessionIDLen = 26

// SocketDir is the folder of a session's sidecar sockets. It is short, because a socket's path must fit in
// maxSocketPath: a session's own folder holds the project's name and can be too long.
func SocketDir(stateDir, session string) string { return filepath.Join(stateDir, "sock", session) }

// socketPath is the path of a sidecar's socket in dir.
func socketPath(dir, name string) string { return filepath.Join(dir, name+".sock") }

var sidecarName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// UnitsConfig is the data part of the units capability (docs/design.md, section 14d, rule 2).
type UnitsConfig struct {
	// Discover makes units from the files of the project's base branch.
	Discover []units.Rule `json:"discover,omitempty"`
	// Samples makes one unit for each sample. It needs the store capability.
	Samples *units.SampleRule `json:"samples,omitempty"`
	// Claims lists the tools whose arguments a claim must cover.
	Claims []ClaimRule `json:"claims,omitempty"`
	// ReadOnly lists the server's tools that change nothing. When it is set, a session must hold a unit to call a
	// tool that is in neither list, so a new tool fails closed.
	ReadOnly []string `json:"readOnly,omitempty"`
	// MaxPerSession is the most units that one session may hold. The default is 1.
	MaxPerSession int `json:"maxPerSession,omitempty"`
	// Submit is how unit_submit checks a unit before it is ready for review.
	Submit *SubmitConfig `json:"submit,omitempty"`
}

// SubmitConfig lists the checks of unit_submit.
type SubmitConfig struct {
	// Checks are tools of the session's server, such as an ERC or a DRC. A unit is ready only when each passes.
	Checks []SubmitCheck `json:"checks,omitempty"`
}

// SubmitCheck is one tool call of the server. The string values of Arguments may hold {unit} and {path}, the
// unit's first path.
type SubmitCheck struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// ClaimRule names a tool argument that a claim must cover.
type ClaimRule struct {
	Tool string `json:"tool"`
	// Arg is the argument's name. A dot reaches into an object, such as "target.path".
	Arg string `json:"arg"`
	// Kind is "path" (a file in the work tree), "sample" (a sample's name or path), "unit" (a unit id) or "range"
	// (an address, which a unit's ranges cover).
	Kind string `json:"kind"`
}

// ClaimKinds are the kinds of a ClaimRule.
var ClaimKinds = []string{"path", "sample", "unit", "range"}

func (u *UnitsConfig) complete(hasStore bool) error {
	for _, r := range u.Discover {
		if err := r.Check(); err != nil {
			return err
		}
	}
	if u.Samples != nil && !hasStore {
		return errors.New("units.samples needs the store capability")
	}
	for _, c := range u.Claims {
		if c.Tool == "" || c.Arg == "" || !slices.Contains(ClaimKinds, c.Kind) {
			return fmt.Errorf("units.claims: %+v needs a tool, an arg, and a kind of path, sample, unit or range", c)
		}
	}
	if u.MaxPerSession <= 0 {
		u.MaxPerSession = 1
	}
	if u.Submit != nil {
		for _, c := range u.Submit.Checks {
			var args map[string]any
			if c.Tool == "" || (len(c.Arguments) > 0 && json.Unmarshal(c.Arguments, &args) != nil) {
				return fmt.Errorf("units.submit.checks: %s needs a tool, and arguments that are an object", c.Tool)
			}
		}
	}
	return nil
}

// SharedConfig is the data part of the shared capability.
type SharedConfig struct {
	// Units are patterns of path.Match on unit ids, such as "iface:*". A matching unit is shared state: its holder
	// owns it, and others ask for a change.
	Units []string `json:"units"`
	// Requires lists which units need which shared units. A unit that needs a shared unit goes stale when the
	// shared unit changes.
	Requires []Requirement `json:"requires,omitempty"`
	// Staleness is what a stale unit may not do (docs/design.md, section 9.3): "notice" (it may do all),
	// "submit" (the default: unit_submit refuses it) or "push" (also, the gate refuses its files).
	Staleness string `json:"staleness,omitempty"`
}

// The values of SharedConfig.Staleness.
const (
	StaleNotice = "notice"
	StaleSubmit = "submit"
	StalePush   = "push"
)

// CacheConfig is how a kind builds the cache of a sample.
type CacheConfig struct {
	// Command is the builder's absolute path, then its arguments. They may hold {sample} (the sample's path),
	// {out} (the folder to fill), {name} and {sha256}.
	Command []string          `json:"command"`
	Env     map[string]string `json:"env,omitempty"`
	// Profile names the way of analysis, such as the loader and base address. One sample has one entry for each
	// profile and version.
	Profile string `json:"profile,omitempty"`
	// Version names the builder's tool versions. A new version makes new entries.
	Version string `json:"version"`
	// Timeout ends a build that takes longer. The default is 30m.
	Timeout Duration `json:"timeout,omitempty"`
	// MaxBytes is the largest entry. The default is 4 GiB.
	MaxBytes int64 `json:"maxBytes,omitempty"`
	// OnUpload builds the cache of each sample when it is uploaded.
	OnUpload bool `json:"onUpload,omitempty"`
}

func (c *CacheConfig) complete() error {
	switch {
	case len(c.Command) == 0 || !filepath.IsAbs(c.Command[0]):
		return errors.New("cache.command must start with an absolute path")
	case strings.TrimSpace(c.Version) == "":
		return errors.New("cache.version is required: name the builder's tool versions")
	case c.Timeout < 0 || c.MaxBytes < 0:
		return errors.New("cache.timeout and cache.maxBytes must not be below zero")
	}
	if c.Profile == "" {
		c.Profile = "default"
	}
	if !ValidName(c.Profile) {
		return fmt.Errorf("cache.profile %q: use 1 to 63 of a-z, 0-9 and -", c.Profile)
	}
	if c.Timeout == 0 {
		c.Timeout = Duration(30 * time.Minute)
	}
	if c.MaxBytes == 0 {
		c.MaxBytes = 4 << 30
	}
	return nil
}

// RecordsConfig maps a server's tools to records (docs/design.md, section 14d).
type RecordsConfig struct {
	// Dir is the folder of the records in the work tree. The default is "notes/". Its last part may be {sample} or
	// {sha8}, such as "notes/{sha8}/": each sample then has a folder. That needs the store capability.
	Dir string `json:"dir,omitempty"`
	// Tools are the tools whose successful calls become records.
	Tools []RecordTool `json:"tools"`
	// Import is a tool of the server that loads a merged file. Before the first call of a session reaches the
	// server, the gateway calls it once for each merged file in the work tree.
	Import *ImportTool `json:"import,omitempty"`
}

// ImportTool is a call of the server. The string values of Arguments may hold {path}, the merged file's absolute
// path, and {dir}, its folder in the work tree.
type ImportTool struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// The templates of RecordsConfig.Dir.
const (
	SampleTemplate = "{sample}"
	SHA8Template   = "{sha8}"
)

// RecordsBase is the part of a records folder before its template, or the whole folder when it has none.
func RecordsBase(dir string) (base string, templated bool) {
	for _, t := range []string{SampleTemplate, SHA8Template} {
		if b, ok := strings.CutSuffix(dir, t+"/"); ok {
			return b, true
		}
	}
	return dir, false
}

// RecordTool maps the arguments of one tool to a record. A dot in an argument's name reaches into an object.
type RecordTool struct {
	Tool string `json:"tool"`
	// Record is the record's kind, such as "name", "type" or "comment".
	Record string `json:"record"`
	// Addr names the argument with the address.
	Addr string `json:"addr"`
	// Value names the argument with the value.
	Value string `json:"value"`
	// Why names the argument with the reason, if the tool has one.
	Why string `json:"why,omitempty"`
}

func (r *RecordsConfig) complete(hasStore bool) error {
	if r.Dir == "" {
		r.Dir = "notes/"
	}
	base, templated := RecordsBase(r.Dir)
	clean := strings.HasSuffix(r.Dir, "/") && !strings.ContainsAny(base, "{}") && (base == "" || gate.ValidEntry(base))
	if !clean || (!templated && base == "") {
		return fmt.Errorf("records.dir %q must be a clean relative folder that ends in /, with {sample} or {sha8} only as its last part", r.Dir)
	}
	if templated && !hasStore {
		return fmt.Errorf("records.dir %q needs the store capability", r.Dir)
	}
	if i := r.Import; i != nil {
		var args map[string]any
		if i.Tool == "" || (len(i.Arguments) > 0 && json.Unmarshal(i.Arguments, &args) != nil) {
			return errors.New("records.import needs a tool, and arguments that are an object")
		}
	}
	if len(r.Tools) == 0 {
		return errors.New("records.tools is empty")
	}
	for _, t := range r.Tools {
		if t.Tool == "" || t.Addr == "" || t.Value == "" || !ValidName(t.Record) {
			return fmt.Errorf("records.tools: %+v needs a tool, an addr, a value, and a record of a-z, 0-9 and -", t)
		}
	}
	return nil
}

// Requirement says that the units that match Unit need the shared units that match Needs.
type Requirement struct {
	Unit  string   `json:"unit"`
	Needs []string `json:"needs"`
}

// IsShared reports whether a unit id is shared state.
func (c *SharedConfig) IsShared(unit string) bool { return matchAny(c.Units, unit) }

// Needs reports whether unit needs the shared unit.
func (c *SharedConfig) Needs(unit, shared string) bool {
	if unit == shared || !c.IsShared(shared) {
		return false
	}
	return slices.ContainsFunc(c.Requires, func(r Requirement) bool { return matchAny([]string{r.Unit}, unit) && matchAny(r.Needs, shared) })
}

func matchAny(patterns []string, s string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		ok, _ := path.Match(p, s) // complete checks every pattern
		return ok
	})
}

func (c *SharedConfig) complete() error {
	if len(c.Units) == 0 {
		return errors.New("shared.units is empty: name the shared units")
	}
	if c.Staleness == "" {
		c.Staleness = StaleSubmit
	}
	if !slices.Contains([]string{StaleNotice, StaleSubmit, StalePush}, c.Staleness) {
		return fmt.Errorf("shared.staleness %q: use notice, submit or push", c.Staleness)
	}
	patterns := slices.Clone(c.Units)
	for _, r := range c.Requires {
		if r.Unit == "" || len(r.Needs) == 0 {
			return fmt.Errorf("shared.requires: %+v needs a unit and the shared units it needs", r)
		}
		patterns = append(append(patterns, r.Unit), r.Needs...)
	}
	for _, p := range patterns {
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("shared: pattern %q: %w", p, err)
		}
	}
	return nil
}

// ServerCommand is how to start a kind's server. Command, its arguments and env values may hold the templates {session},
// {project}, {workspace} and {home}.
type ServerCommand struct {
	// Command is the server's absolute path, then its arguments.
	Command []string `json:"command"`
	// Env is the whole environment of the server. The gateway adds the SWITCHBOARD_ variables.
	Env map[string]string `json:"env,omitempty"`
}

// Duration is a time.Duration that reads and writes as a Go duration string, such as "30m".
type Duration time.Duration

// UnmarshalJSON reads a duration string.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration: %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("duration: %w", err)
	}
	*d = Duration(v)
	return nil
}

// MarshalJSON writes a duration string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// String writes the duration as Go does, such as "30m0s".
func (d Duration) String() string { return time.Duration(d).String() }

var nameRule = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// ValidName reports whether s may name a kind or a project: 1 to 63 of a-z, 0-9 and -, not starting with -.
func ValidName(s string) bool { return nameRule.MatchString(s) }

// capabilityNeeds lists what each capability needs (docs/design.md, section 3). The ones that this version does
// not have are not in the list.
//
// The gateway runs the hooks of a kind's capabilities in the order of capabilityOrder, whatever the order in the
// config: the relay must wait for the push only after the workspace has made its WIP commit.
var capabilityNeeds = map[string][]string{
	"workspace": nil,
	"relay":     {"workspace"},
	"units":     {"workspace"},
	"shared":    {"units"},
	"cache":     {"store"},
	"store":     nil,
	"sidecars":  nil,
	"records":   {"units"},
	"view":      nil,
}

// coreCapabilities are part of the gateway: they need no Factory. The sidecars start with the server, and the
// probe has no session for a hook to run in.
var coreCapabilities = []string{"sidecars", "view"}

var capabilityOrder = []string{"workspace", "store", "cache", "units", "shared", "records", "relay", "sidecars", "view"}

// The types of a view.
const (
	// ViewVNC is a live display, such as a browser's, that the portal embeds.
	ViewVNC = "vnc"
	// ViewRender is images of a project's commit, such as board renders, that a builder makes.
	ViewRender = "render"
)

// ViewConfig is a kind's view in the portal (docs/design.md, section 12.6).
type ViewConfig struct {
	// Type is ViewVNC or ViewRender.
	Type string `json:"type"`
	// URL is the display's address through the edge, such as "https://edge.example/novnc/vnc.html?path=chromium".
	// Only a vnc view has it.
	URL string `json:"url,omitempty"`
	// Command is the render builder's absolute path, then its arguments. They may hold {src} (the work tree at the
	// commit), {out} (the folder to fill with images) and {commit}. Only a render view has it.
	Command []string          `json:"command,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	// Version names the builder's tool versions. A new version makes new renders.
	Version string `json:"version,omitempty"`
	// Timeout ends a render that takes longer. The default is 5m.
	Timeout Duration `json:"timeout,omitempty"`
	// MaxBytes is the most that the images of one commit can use. The default is 256 MiB.
	MaxBytes int64 `json:"maxBytes,omitempty"`
}

func (v *ViewConfig) complete(workspace string) error {
	switch v.Type {
	case ViewVNC:
		if !httpURL(v.URL) {
			return errors.New("view.url must be an http or https address")
		}
		if len(v.Command) > 0 || len(v.Env) > 0 || v.Version != "" || v.Timeout != 0 || v.MaxBytes != 0 {
			return errors.New("a vnc view has only a url")
		}
		return nil
	case ViewRender:
		switch {
		case v.URL != "":
			return errors.New("a render view has no url")
		case workspace != "git":
			return errors.New("a render view needs workspace git: it renders a project's commits")
		case len(v.Command) == 0 || !filepath.IsAbs(v.Command[0]):
			return errors.New("view.command must start with an absolute path")
		case v.Timeout < 0 || v.MaxBytes < 0:
			return errors.New("view.timeout and view.maxBytes must not be below zero")
		}
		if v.Timeout == 0 {
			v.Timeout = Duration(5 * time.Minute)
		}
		if v.MaxBytes == 0 {
			v.MaxBytes = 256 << 20
		}
		return nil
	}
	return fmt.Errorf("view type %q: use vnc or render", v.Type)
}

// httpURL reports whether s is an http or https address with a host.
func httpURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// LoadConfig reads, checks and completes a config file.
func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path comes from the command line of the service.
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return ParseConfig(b)
}

// ParseConfig reads a config. Unknown fields are errors, so a typing mistake does not pass in silence.
func ParseConfig(b []byte) (Config, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	var c Config
	if err := d.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	if err := c.complete(); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return c, nil
}

func (c *Config) complete() error {
	if c.Listen == "" {
		return errors.New("listen is empty")
	}
	if !filepath.IsAbs(c.StateDir) {
		return fmt.Errorf("stateDir %q is not an absolute path", c.StateDir)
	}
	if err := c.checkSizes(); err != nil {
		return err
	}
	if c.parkedRetention() < 0 {
		return fmt.Errorf("parkedRetention %s is below zero", c.parkedRetention())
	}
	if _, err := ParsePrefixes(c.TrustedProxies); err != nil {
		return err
	}
	if c.MaxSessionsPerClient < 0 {
		return fmt.Errorf("maxSessionsPerClient %d is below zero", c.MaxSessionsPerClient)
	}
	if c.MaxBody == 0 {
		c.MaxBody = DefaultMaxBody
	}
	if c.Git == "" {
		c.Git = "git"
	}
	if len(c.Kinds) == 0 {
		return errors.New("no kinds")
	}
	for _, name := range c.KindNames() {
		k := c.Kinds[name]
		if err := c.completeKind(name, &k); err != nil {
			return fmt.Errorf("kind %s: %w", name, err)
		}
		c.Kinds[name] = k
	}
	if c.Runner != nil && !filepath.IsAbs(c.Runner.Socket) {
		return errors.New("runner: an absolute socket is required")
	}
	if c.Relay != nil && (c.Relay.Listen == "" || !filepath.IsAbs(c.Relay.SecretFile)) {
		return errors.New("relay: listen and an absolute secretFile are required")
	}
	if c.Portal != nil {
		return c.Portal.complete()
	}
	return nil
}

// completeKind completes a kind, and checks it against the rest of the config.
func (c *Config) completeKind(name string, k *Kind) error {
	if err := k.complete(name); err != nil {
		return err
	}
	if err := k.checkSocketPaths(c.StateDir); err != nil {
		return err
	}
	// A reserve above the budget can never be admitted, and each try would evict idle sessions for nothing.
	if c.MemoryBudget > 0 && k.MemoryReserve > c.MemoryBudget {
		return fmt.Errorf("memoryReserve %d is above memoryBudget %d", k.MemoryReserve, c.MemoryBudget)
	}
	if k.Has("relay") && c.Relay == nil {
		return errors.New("capability relay needs the relay listener")
	}
	if c.Runner != nil && len(k.Sidecars) > 0 {
		return errors.New("sidecars do not work with the runner in this version")
	}
	return nil
}

// checkSizes refuses a size below zero. Zero means the default or no limit, but a negative size is a mistake: it
// must not become the default in silence.
func (c *Config) checkSizes() error {
	for _, f := range []struct {
		name string
		v    int64
	}{{"maxBody", c.MaxBody}, {"memoryBudget", c.MemoryBudget}, {"samples.maxFile", c.Samples.MaxFile}, {"samples.quota", c.Samples.Quota}} {
		if f.v < 0 {
			return fmt.Errorf("%s %d is below zero", f.name, f.v)
		}
	}
	return nil
}

// KindNames gives the kind names in order.
func (c *Config) KindNames() []string {
	return slices.Sorted(maps.Keys(c.Kinds))
}

func (k *Kind) complete(name string) error {
	if !ValidName(name) {
		return fmt.Errorf("name %q: use 1 to 63 of a-z, 0-9 and -, starting with a letter or digit", name)
	}
	if len(k.Server.Command) == 0 || !filepath.IsAbs(k.Server.Command[0]) {
		return errors.New("server.command must start with an absolute path")
	}
	if err := k.checkCapabilities(); err != nil {
		return err
	}
	if err := k.checkNotNegative(); err != nil {
		return err
	}
	setDefault(&k.IdleTimeout, DefaultIdleTimeout)
	setDefault(&k.CallTimeout, DefaultCallTimeout)
	setDefault(&k.StopGrace, DefaultStopGrace)
	setDefault(&k.EvictAfterIdle, DefaultEvictAfterIdle)
	if k.MemoryReserve < 0 {
		return errors.New("memoryReserve is below zero")
	}
	if k.MaxSessions == 0 {
		k.MaxSessions = DefaultMaxSessions
	}
	return nil
}

// checkNotNegative refuses a negative limit. Zero means the default, but a negative value is a mistake: it must not
// become the default in silence.
func (k *Kind) checkNotNegative() error {
	for _, f := range []struct {
		name string
		d    Duration
	}{{"idleTimeout", k.IdleTimeout}, {"callTimeout", k.CallTimeout}, {"stopGrace", k.StopGrace}, {"evictAfterIdle", k.EvictAfterIdle}} {
		if f.d < 0 {
			return fmt.Errorf("%s %s is below zero", f.name, f.d)
		}
	}
	if k.MaxSessions < 0 {
		return fmt.Errorf("maxSessions %d is below zero", k.MaxSessions)
	}
	return nil
}

// checkCapabilities checks what each capability needs, and sets the default workspace.
func (k *Kind) checkCapabilities() error {
	for _, c := range k.Capabilities {
		needs, ok := capabilityNeeds[c]
		if !ok {
			return fmt.Errorf("capability %q is not known to this version", c)
		}
		for _, n := range needs {
			if !k.Has(n) {
				return fmt.Errorf("capability %q needs %q", c, n)
			}
		}
	}
	slices.SortFunc(k.Capabilities, func(a, b string) int {
		return slices.Index(capabilityOrder, a) - slices.Index(capabilityOrder, b)
	})
	k.Capabilities = slices.Compact(k.Capabilities)
	hasWorkspace := k.Has("workspace")
	switch {
	case hasWorkspace && k.Workspace == "":
		k.Workspace = "scratch"
	case hasWorkspace && k.Workspace != "scratch" && k.Workspace != "git":
		return fmt.Errorf("workspace %q: use scratch or git", k.Workspace)
	case !hasWorkspace && k.Workspace != "":
		return errors.New("workspace is set, but the workspace capability is not")
	}
	for _, c := range []string{"relay", "units"} {
		if k.Has(c) && k.Workspace != "git" {
			return fmt.Errorf("capability %q needs workspace git", c)
		}
	}
	if k.Workspace == "git" && !k.Projects {
		return errors.New("workspace git needs projects: a repository belongs to a project")
	}
	if err := k.completeSidecars(); err != nil {
		return err
	}
	if err := k.completeView(); err != nil {
		return err
	}
	return k.completeUnits()
}

// completeView checks the view against the capability.
func (k *Kind) completeView() error {
	switch {
	case k.Has("view") && k.View == nil:
		return errors.New("the view capability needs view.type")
	case !k.Has("view") && k.View != nil:
		return errors.New("view is set, but the view capability is not")
	case k.View != nil:
		return k.View.complete(k.Workspace)
	}
	return nil
}

// completeSidecars checks the sidecars against the capability, and sets their defaults.
func (k *Kind) completeSidecars() error {
	switch {
	case k.Has("sidecars") && len(k.Sidecars) == 0:
		return errors.New("capability sidecars needs at least one sidecar")
	case !k.Has("sidecars") && len(k.Sidecars) > 0:
		return errors.New("sidecars is set, but the sidecars capability is not")
	}
	for name, sc := range k.Sidecars {
		if !sidecarName.MatchString(name) {
			return fmt.Errorf("sidecar %q: use 1 to 32 of a-z, 0-9 and -, starting with a letter or digit", name)
		}
		if len(sc.Command) == 0 || !filepath.IsAbs(sc.Command[0]) {
			return fmt.Errorf("sidecar %s: command must start with an absolute path", name)
		}
		switch sc.Ready {
		case "":
			sc.Ready = "socket"
		case "socket", "start":
		default:
			return fmt.Errorf("sidecar %s: ready %q: use socket or start", name, sc.Ready)
		}
		if sc.StartTimeout < 0 {
			return fmt.Errorf("sidecar %s: startTimeout %s is below zero", name, sc.StartTimeout)
		}
		setDefault(&sc.StartTimeout, DefaultSidecarStartTimeout)
		k.Sidecars[name] = sc
	}
	return nil
}

// checkSocketPaths refuses a state folder so long that a sidecar's socket path would not fit.
func (k *Kind) checkSocketPaths(stateDir string) error {
	for name := range k.Sidecars {
		if p := socketPath(SocketDir(stateDir, strings.Repeat("x", sessionIDLen)), name); len(p) > maxSocketPath {
			return fmt.Errorf("sidecar %s: its socket path %s is longer than %d bytes: use a shorter stateDir", name, p, maxSocketPath)
		}
	}
	return nil
}

// completeUnits checks the units config against the capability, and sets its defaults.
func (k *Kind) completeUnits() error {
	switch {
	case k.Has("units") && k.Units == nil:
		k.Units = &UnitsConfig{}
	case !k.Has("units") && k.Units != nil:
		return errors.New("units is set, but the units capability is not")
	}
	if k.Units != nil {
		if err := k.Units.complete(k.Has("store")); err != nil {
			return err
		}
	}
	switch {
	case k.Has("shared") && k.Shared == nil:
		return errors.New("the shared capability needs shared.units")
	case !k.Has("shared") && k.Shared != nil:
		return errors.New("shared is set, but the shared capability is not")
	case k.Shared != nil:
		if err := k.Shared.complete(); err != nil {
			return err
		}
	}
	switch {
	case k.Has("cache") && k.Cache == nil:
		return errors.New("the cache capability needs cache.command and cache.version")
	case !k.Has("cache") && k.Cache != nil:
		return errors.New("cache is set, but the cache capability is not")
	case k.Cache != nil:
		if err := k.Cache.complete(); err != nil {
			return err
		}
	}
	switch {
	case k.Has("records") && k.Records == nil:
		return errors.New("the records capability needs records.tools")
	case !k.Has("records") && k.Records != nil:
		return errors.New("records is set, but the records capability is not")
	case k.Records != nil:
		return k.Records.complete(k.Has("store"))
	}
	return nil
}

// Has reports whether the kind uses a capability.
func (k *Kind) Has(capability string) bool { return slices.Contains(k.Capabilities, capability) }

func setDefault(d *Duration, v time.Duration) {
	if *d <= 0 {
		*d = Duration(v)
	}
}

// reservedHosts are the first parts of the portal's own paths, so a host cannot use them.
var reservedHosts = []string{"api", "static", "hosts", "endpoints"}

func (p *PortalListener) complete() error {
	if p.Listen == "" || len(p.TrustedProxies) == 0 {
		return errors.New("portal: listen and trustedProxies are required")
	}
	if _, err := p.Prefixes(); err != nil {
		return fmt.Errorf("portal: %w", err)
	}
	if p.Host == "" {
		p.Host = "local"
	}
	if !ValidName(p.Host) || slices.Contains(reservedHosts, p.Host) {
		return fmt.Errorf("portal: host %q: use 1 to 63 of a-z, 0-9 and -, but not %s", p.Host, strings.Join(reservedHosts, " or "))
	}
	p.MCPBase = strings.TrimSuffix(p.MCPBase, "/")
	if e := p.Endpoints; e != nil {
		if !httpURL(e.MetricsURL) || (e.DashboardURL != "" && !httpURL(strings.ReplaceAll(e.DashboardURL, "{target}", "t"))) {
			return errors.New("portal: endpoints.metricsUrl and endpoints.dashboardUrl must be http or https addresses")
		}
		e.MetricsURL = strings.TrimSuffix(e.MetricsURL, "/")
	}
	return p.checkHub()
}

// checkHub checks the hub of a peer and the peers of a hub (docs/design.md, section 12.7).
func (p *PortalListener) checkHub() error {
	if h := p.Hub; h != nil {
		if _, err := netip.ParseAddr(h.Address); err != nil || !filepath.IsAbs(h.TokenFile) {
			return errors.New("portal: hub needs an IP address and an absolute tokenFile")
		}
	}
	for name, peer := range p.Peers {
		if !ValidName(name) || slices.Contains(reservedHosts, name) || name == p.Host {
			return fmt.Errorf("portal: peer %q: use a host name of 1 to 63 of a-z, 0-9 and -, not this host's own, and not %s", name, strings.Join(reservedHosts, " or "))
		}
		u, err := url.Parse(peer.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.Trim(u.Path, "/") != "" {
			return fmt.Errorf("portal: peer %s: url must be http or https with a host and no path", name)
		}
		if !filepath.IsAbs(peer.TokenFile) {
			return fmt.Errorf("portal: peer %s: an absolute tokenFile is required", name)
		}
	}
	return nil
}
