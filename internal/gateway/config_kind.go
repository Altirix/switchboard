package gateway

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/runner"
)

// This file is the kind part of the config: the server, its capabilities, sidecars and view.

// Kind is one kind of server and the capabilities it uses (docs/design.md, sections 3 and 14c).
type Kind struct {
	Capabilities []string `json:"capabilities,omitempty"`
	// Workspace is "scratch" or "git". It needs the workspace capability.
	Workspace string `json:"workspace,omitempty"`
	// Projects is true when projects of this kind are added as data. When false, the kind is one endpoint, at
	// /<kind>/mcp.
	Projects bool          `json:"projects,omitempty"`
	Server   ServerCommand `json:"server"`
	// Tools, when set, filter the tools of the server that a client of the project's own endpoint sees and calls.
	Tools *ToolFilter `json:"tools,omitempty"`
	// Endpoints are more MCP addresses of each project, by name, each with its own server or tools
	// (docs/design.md, section 14e).
	Endpoints map[string]EndpointConfig `json:"endpoints,omitempty"`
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
	// SharedTmp gives a session's server and sidecars one private /tmp, such as for an X display and a browser. It
	// needs the sidecars capability and the runner. Without it, each unit has a /tmp of its own.
	SharedTmp bool `json:"sharedTmp,omitempty"`
	// View is what the portal shows of the kind's servers (docs/design.md, section 12.6). It needs the view
	// capability.
	View *ViewConfig `json:"view,omitempty"`
	// Data marks a kind whose projects hold the owner's private data, such as samples. A scope that holds such a
	// project cannot open a profile that reads the web (docs/design.md, section 12.3).
	Data bool `json:"data,omitempty"`
	// runner is the remote runner that runs the kind, from RunnersConfig, or "" for the gateway's own host.
	runner string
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
func SocketDir(stateDir, session string) string { return runner.SocketDir(stateDir, session) }

// SidecarSocket is the path of the socket of a session's sidecar.
func SidecarSocket(stateDir, session, name string) string {
	return socketPath(SocketDir(stateDir, session), name)
}

// socketPath is the path of a sidecar's socket in dir.
func socketPath(dir, name string) string { return filepath.Join(dir, name+".sock") }

var sidecarName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// ServerCommand is how to start a kind's server. Command, its arguments and env values may hold the templates {session},
// {project}, {workspace} and {home}.
type ServerCommand struct {
	// Command is the server's absolute path, then its arguments.
	Command []string `json:"command"`
	// Env is the whole environment of the server. The gateway adds the SWITCHBOARD_ variables.
	Env map[string]string `json:"env,omitempty"`
}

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
	// Its path and query may hold {session} and {project}: the view is then one display for each session. Only a
	// vnc view has it, in place of Sidecar.
	URL string `json:"url,omitempty"`
	// Sidecar names the kind's sidecar that serves each session's display as a WebSocket on its socket, such as
	// websockify. The portal passes only the WebSocket on to it. Only a vnc view has it, in place of URL.
	Sidecar string `json:"sidecar,omitempty"`
	// Web is the absolute path of the folder of the display's page and files, such as noVNC's. The portal serves
	// them itself: the server of a session can change the sidecar's socket, so no page comes from the sidecar. A
	// view with Sidecar needs it.
	Web string `json:"web,omitempty"`
	// Path is the display's page in Web. It may hold {display}: the portal's path of the display's folder, without
	// the first slash. The WebSocket is {display}/websockify. The default is DefaultViewPath. Only a view with
	// Sidecar has it.
	Path string `json:"path,omitempty"`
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

// DefaultViewPath is the default ViewConfig.Path: noVNC's page, which connects at once to the display's WebSocket.
const DefaultViewPath = "vnc.html?autoconnect=1&resize=remote&path={display}/websockify"

// PerSession reports whether the view is one display for each session, not one for the whole kind.
func (v *ViewConfig) PerSession() bool {
	return v.Sidecar != "" || strings.Contains(v.URL, "{session}") || strings.Contains(v.URL, "{project}")
}

// SessionURL gives URL with the templates filled in for a session. Each value is escaped, so that it is one part
// of the path or the query.
func (v *ViewConfig) SessionURL(project, session string) string {
	return strings.NewReplacer("{session}", escapeAll(session), "{project}", escapeAll(project)).Replace(v.URL)
}

// Page gives Path with {display} filled in.
func (v *ViewConfig) Page(display string) string {
	return strings.ReplaceAll(v.Path, "{display}", display)
}

// escapeAll escapes each byte of s that is not unreserved in a URL (RFC 3986, section 2.3). QueryEscape writes a
// space as "+", and a "+" of s as "%2B".
func escapeAll(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func (v *ViewConfig) complete(k *Kind) error {
	switch v.Type {
	case ViewVNC:
		if len(v.Command) > 0 || len(v.Env) > 0 || v.Version != "" || v.Timeout != 0 || v.MaxBytes != 0 {
			return errors.New("a vnc view has only a url, or a sidecar, web and path")
		}
		return v.completeVNC(k)
	case ViewRender:
		switch {
		case v.URL != "" || v.Sidecar != "" || v.Web != "" || v.Path != "":
			return errors.New("a render view has no url, sidecar, web or path")
		case k.Workspace != "git":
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

// checkViewFolders checks on the host that the view.web of each kind is a folder. It is a check of the host, not of
// the config, so New makes it at start, and ParseConfig does not.
func (c *Config) checkViewFolders() error {
	var problems []error
	for _, name := range c.KindNames() {
		if v := c.Kinds[name].View; v != nil && v.Web != "" {
			if fi, err := os.Stat(v.Web); err != nil || !fi.IsDir() {
				problems = append(problems, fmt.Errorf("kind %s: view.web %s is not a folder", name, v.Web))
			}
		}
	}
	return errors.Join(problems...)
}

// completeVNC checks the display of a vnc view: an address, or a sidecar of the kind and a page in it.
func (v *ViewConfig) completeVNC(k *Kind) error {
	switch {
	case v.URL != "" && v.Sidecar != "":
		return errors.New("view.url and view.sidecar exclude each other: use one")
	case v.Sidecar != "":
		// A remote runner names its sidecars when it connects: checkOffer checks the view's then.
		if _, ok := k.Sidecars[v.Sidecar]; !ok && k.runner == "" {
			return fmt.Errorf("view.sidecar %q is not a sidecar of the kind", v.Sidecar)
		}
		if !filepath.IsAbs(v.Web) {
			return errors.New("view.web must be the absolute path of the display's files, such as noVNC's")
		}
		if v.Path == "" {
			v.Path = DefaultViewPath
		}
		// A path that starts with a slash may name another host: "//host/".
		if u, err := url.Parse(v.Page("display")); err != nil || u.IsAbs() || strings.HasPrefix(v.Path, "/") {
			return fmt.Errorf("view.path %q must be a path relative to view.web", v.Path)
		}
		return nil
	case v.Path != "" || v.Web != "":
		return errors.New("view.path and view.web need view.sidecar")
	case v.URL == "":
		return errors.New("a vnc view needs view.url or view.sidecar")
	}
	if !httpURL(v.SessionURL("p", "s")) {
		return errors.New("view.url must be an http or https address")
	}
	// A template in the host is not a valid host, so the address does not parse.
	if _, err := url.Parse(v.URL); err != nil {
		return errors.New("view.url may hold {session} and {project} only in its path and query")
	}
	return nil
}

// completeKind completes a kind, and checks it against the rest of the config.
func (c *Config) completeKind(name string, k *Kind) error {
	if k.runner != "" {
		if err := k.checkRemote(); err != nil {
			return err
		}
	}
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
	switch {
	case k.SharedTmp && len(k.Sidecars) == 0:
		return errors.New("sharedTmp needs sidecars: it shares /tmp between the server and its sidecars")
	case k.SharedTmp && c.Runner == nil:
		return errors.New("sharedTmp needs the runner: without it, every server shares the machine's /tmp")
	}
	return nil
}

func (k *Kind) complete(name string) error {
	if !ValidName(name) {
		return fmt.Errorf("name %q: use 1 to 63 of a-z, 0-9 and -, starting with a letter or digit", name)
	}
	if k.runner == "" && (len(k.Server.Command) == 0 || !filepath.IsAbs(k.Server.Command[0])) {
		return errors.New("server.command must start with an absolute path")
	}
	if err := k.checkCapabilities(); err != nil {
		return err
	}
	if err := k.completeEndpoints(); err != nil {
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
		return k.View.complete(k)
	}
	return nil
}

// completeSidecars checks the sidecars against the capability, and sets their defaults.
func (k *Kind) completeSidecars() error {
	switch {
	case k.Has("sidecars") && len(k.Sidecars) == 0 && k.runner == "":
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
