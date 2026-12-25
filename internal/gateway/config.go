package gateway

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/remote"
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
	// DefaultMinFreeSpace is the free space that the readiness probe asks of the state folder: 1 GiB.
	DefaultMinFreeSpace = 1 << 30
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
	// SessionsPerClientBy is ClientByName (the default) or ClientByUser. With ClientByUser, maxSessionsPerClient
	// counts the sessions of the user of an OAuth token, across scopes. A session without a user counts by its
	// client name.
	SessionsPerClientBy string `json:"sessionsPerClientBy,omitempty"`
	// Scopes is ScopesOptional (the default) or ScopesRequired (docs/gateway.md, section 12.3).
	Scopes string `json:"scopes,omitempty"`
	// CallLog is what the log holds of each tools/call: CallLogFull (the default), CallLogNoArguments or CallLogOff
	// (docs/gateway.md, section 12.4).
	CallLog string `json:"callLog,omitempty"`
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
	// Runners are the remote runners, on other hosts, and the listener that they dial (docs/design.md, section 6.6).
	Runners *RunnersConfig `json:"runners,omitempty"`
	// Portal is the owner's web portal (docs/portal.md). Without it, there is no portal.
	Portal *PortalListener `json:"portal,omitempty"`
	// MemoryBudget is the memory, in bytes, that the sessions of all kinds may reserve together. Zero means no
	// memory admission (docs/design.md, section 11.1).
	MemoryBudget int64 `json:"memoryBudget,omitempty"`
	// MinFreeSpace is the free space, in bytes, that the state folder must have for the readiness probe to pass
	// (docs/gateway.md, section 12.3). Zero means DefaultMinFreeSpace.
	MinFreeSpace int64 `json:"minFreeSpace,omitempty"`
	// Samples are the limits of the sample store (docs/design.md, section 10.3). Zero means the default.
	Samples SampleLimits `json:"samples,omitzero"`
	// ParkedRetention is how long a parked session keeps its work before the gateway deletes it. Unset means
	// DefaultParkedRetention. Zero keeps each parked session until the owner discards it.
	ParkedRetention *conf.Duration `json:"parkedRetention,omitempty"`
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

// RunnerClient is where the runner of the gateway's host reaches the gateway. That runner is a shared remote runner
// (docs/design.md, section 6.5): it dials the gateway's unix socket, and runs every kind that no remote runner runs.
type RunnerClient struct {
	// Socket is the unix socket that the gateway listens on for the runner. It is in a folder that only the gateway
	// and root may enter.
	Socket string `json:"socket"`
	// TokenFile holds the runner's token. The runner has the same token in its config.
	TokenFile string `json:"tokenFile"`
}

// LocalRunner is the name of the runner of the gateway's host. No remote runner may have it.
const LocalRunner = remote.SharedName

// runsOf gives the runner that starts a kind's units: its remote runner, or LocalRunner when the config has the
// runner of the gateway's host, or "" for the gateway's child processes.
func (c *Config) runsOf(k Kind) string {
	if k.runner == "" && c.Runner != nil {
		return LocalRunner
	}
	return k.runner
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

// Warnings are the weak parts of a valid config, as text for the log and for -check. The gateway starts with them.
func (c *Config) Warnings() []string {
	switch {
	case len(c.TrustedProxies) > 0 && c.Scopes == ScopesRequired:
		return nil
	case len(c.TrustedProxies) > 0:
		return []string{"scopes is optional: a request from the edge with no scope reaches every project. " +
			"Set scopes to required once each agent has a scope's key"}
	case c.Scopes == ScopesRequired:
		// The gateway reads a scope only from trustedProxies, so it refuses every request.
		return []string{"scopes is required, but trustedProxies is empty: every request is refused. " +
			"Set trustedProxies to the edge's addresses"}
	}
	// Without a name from the edge, the session's secret id is the only credential (docs/gateway.md, section 12.1).
	return []string{"no edge names the clients: the secret session id alone opens a session. " +
		"Set trustedProxies to the edge's addresses, and let the edge set X-MCP-Client or X-Switchboard-Scope. " +
		"Or set scopes to required"}
}

// ParseConfig reads a config. Unknown fields are errors, so a typing mistake does not pass in silence. It checks
// the config itself, not the host: it reads no file and opens no port. The error joins every problem that it finds,
// one for each part of the config, so a fix of one problem does not only show the next.
func ParseConfig(b []byte) (Config, error) {
	var c Config
	if err := conf.Decode(b, &c); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	if problems := c.completeAll(); len(problems) > 0 {
		for i, p := range problems {
			problems[i] = fmt.Errorf("config: %w", p)
		}
		return Config{}, errors.Join(problems...)
	}
	return c, nil
}

// completeAll checks and completes each part of the config, and gives the problem of each part that has one.
func (c *Config) completeAll() []error {
	var problems []error
	add := func(err error) {
		if err != nil {
			problems = append(problems, err)
		}
	}
	add(c.completeTop())
	var remoteOf map[string]string // The runner of each remote kind.
	if c.Runners != nil {
		var err error
		remoteOf, err = c.Runners.complete(c.Kinds)
		add(err)
	}
	for _, name := range c.KindNames() {
		k := c.Kinds[name]
		k.runner = remoteOf[name]
		k.runs = c.runsOf(k)
		if err := c.completeKind(name, &k); err != nil {
			add(fmt.Errorf("kind %s: %w", name, err))
			continue
		}
		c.Kinds[name] = k
	}
	if c.Runner != nil {
		add(c.Runner.complete())
	}
	if c.Relay != nil && (c.Relay.Listen == "" || !filepath.IsAbs(c.Relay.SecretFile)) {
		add(errors.New("relay: listen and an absolute secretFile are required"))
	}
	if c.Portal != nil {
		add(c.Portal.complete(c.StateDir))
	}
	return problems
}

// completeTop checks and completes the fields at the top of the config.
func (c *Config) completeTop() error {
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
	switch c.SessionsPerClientBy {
	case "":
		c.SessionsPerClientBy = ClientByName
	case ClientByName, ClientByUser:
	default:
		return fmt.Errorf("sessionsPerClientBy %q: use %s or %s", c.SessionsPerClientBy, ClientByName, ClientByUser)
	}
	switch c.Scopes {
	case "":
		c.Scopes = ScopesOptional
	case ScopesOptional, ScopesRequired:
	default:
		return fmt.Errorf("scopes %q: use %s or %s", c.Scopes, ScopesOptional, ScopesRequired)
	}
	switch c.CallLog {
	case "":
		c.CallLog = CallLogFull
	case CallLogFull, CallLogNoArguments, CallLogOff:
	default:
		return fmt.Errorf("callLog %q: use %s, %s or %s", c.CallLog, CallLogFull, CallLogNoArguments, CallLogOff)
	}
	if c.MaxBody == 0 {
		c.MaxBody = DefaultMaxBody
	}
	if c.MinFreeSpace == 0 {
		c.MinFreeSpace = DefaultMinFreeSpace
	}
	if c.Git == "" {
		c.Git = "git"
	}
	if len(c.Kinds) == 0 {
		return errors.New("no kinds")
	}
	return nil
}

// checkSizes refuses a size below zero. Zero means the default or no limit, but a negative size is a mistake: it
// must not become the default in silence.
func (c *Config) checkSizes() error {
	for _, f := range []struct {
		name string
		v    int64
	}{{"maxBody", c.MaxBody}, {"memoryBudget", c.MemoryBudget}, {"minFreeSpace", c.MinFreeSpace}, {"samples.maxFile", c.Samples.MaxFile}, {"samples.quota", c.Samples.Quota}} {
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

func (r *RunnerClient) complete() error {
	if !filepath.IsAbs(r.Socket) || !filepath.IsAbs(r.TokenFile) {
		return errors.New("runner: an absolute socket and tokenFile are required")
	}
	return nil
}
