package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"time"
)

// Defaults of the config (docs/design.md, sections 5.4 and 12.8).
const (
	DefaultIdleTimeout = 30 * time.Minute
	DefaultCallTimeout = time.Hour
	DefaultStopGrace   = 10 * time.Second
	DefaultMaxBody     = 4 << 20
	DefaultMaxSessions = 3
)

// Config is the gateway's config file, written by the NixOS module (docs/gateway.md). It holds setup only.
// Projects are user data in the state folder (docs/design.md, section 14a).
type Config struct {
	// Listen is the address of the MCP listener, such as "127.0.0.1:8411".
	Listen string `json:"listen"`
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
	// Samples are the limits of the sample store (docs/design.md, section 10.3). Zero means the default.
	Samples SampleLimits `json:"samples,omitzero"`
}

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
	"store":     nil,
}

var capabilityOrder = []string{"workspace", "store", "units", "relay"}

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
	if c.MaxBody <= 0 {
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
		if err := k.complete(name); err != nil {
			return fmt.Errorf("kind %s: %w", name, err)
		}
		if k.Has("relay") && c.Relay == nil {
			return fmt.Errorf("kind %s: capability relay needs the relay listener", name)
		}
		c.Kinds[name] = k
	}
	if c.Relay != nil && (c.Relay.Listen == "" || !filepath.IsAbs(c.Relay.SecretFile)) {
		return errors.New("relay: listen and an absolute secretFile are required")
	}
	return nil
}

// KindNames gives the kind names in order.
func (c *Config) KindNames() []string {
	names := make([]string, 0, len(c.Kinds))
	for n := range c.Kinds {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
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
	setDefault(&k.IdleTimeout, DefaultIdleTimeout)
	setDefault(&k.CallTimeout, DefaultCallTimeout)
	setDefault(&k.StopGrace, DefaultStopGrace)
	if k.MaxSessions <= 0 {
		k.MaxSessions = DefaultMaxSessions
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
			if !slices.Contains(k.Capabilities, n) {
				return fmt.Errorf("capability %q needs %q", c, n)
			}
		}
	}
	slices.SortFunc(k.Capabilities, func(a, b string) int {
		return slices.Index(capabilityOrder, a) - slices.Index(capabilityOrder, b)
	})
	k.Capabilities = slices.Compact(k.Capabilities)
	hasWorkspace := slices.Contains(k.Capabilities, "workspace")
	switch {
	case hasWorkspace && k.Workspace == "":
		k.Workspace = "scratch"
	case hasWorkspace && k.Workspace != "scratch" && k.Workspace != "git":
		return fmt.Errorf("workspace %q: use scratch or git", k.Workspace)
	case !hasWorkspace && k.Workspace != "":
		return errors.New("workspace is set, but the workspace capability is not")
	}
	for _, c := range []string{"relay", "units"} {
		if slices.Contains(k.Capabilities, c) && k.Workspace != "git" {
			return fmt.Errorf("capability %q needs workspace git", c)
		}
	}
	if k.Workspace == "git" && !k.Projects {
		return errors.New("workspace git needs projects: a repository belongs to a project")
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
