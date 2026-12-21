package remote

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/runner"
)

// DefaultGrace is the default Config.ReconnectGrace.
const DefaultGrace = 2 * time.Minute

// SharedName is the name of the shared runner: the gateway knows it by this name.
const SharedName = "local"

// Config is the remote runner's config file. The NixOS module writes it.
type Config struct {
	// Gateway is the address of the gateway's runner listener, such as "https://gateway.example:8403". With
	// Insecure it is "http://...". A shared runner dials the gateway's unix socket: "unix:/path".
	Gateway string `json:"gateway"`
	// Shared is true for the runner on the gateway's own host. Its sessions work in the gateway's session folders,
	// with the project's samples and cache read only. It also locks paths in live sessions, and runs builds.
	// StateDir is then the gateway's state folder.
	Shared bool `json:"shared,omitempty"`
	// Name is the runner's name in the gateway's config. A shared runner is always SharedName.
	Name string `json:"name"`
	// TokenFile holds the runner's token. The gateway has the same token in a file of its own.
	TokenFile string `json:"tokenFile"`
	// CertSHA256 pins the gateway's certificate, or CAFile holds the CA that signs it. One of them is required,
	// unless Insecure.
	CertSHA256 string `json:"certSha256,omitempty"`
	CAFile     string `json:"caFile,omitempty"`
	// Insecure speaks plain TCP. It is for tests only: the token goes in clear.
	Insecure bool `json:"insecure,omitempty"`
	// StateDir holds the sessions' folders and sockets.
	StateDir string `json:"stateDir"`
	// Group is the group of each unit and of the sessions' folders.
	Group string `json:"group"`
	// ReconnectGrace is how long the runner keeps its sessions when the connection drops. The default is 2m.
	ReconnectGrace conf.Duration `json:"reconnectGrace,omitempty"`
	// SystemdRun and Systemctl are the paths of the systemd tools. The defaults find them on PATH.
	SystemdRun string `json:"systemdRun,omitempty"`
	Systemctl  string `json:"systemctl,omitempty"`
	// Kinds are the kinds that the runner offers, by name.
	Kinds map[string]Kind `json:"kinds"`
}

// Kind is all that the runner needs to start a kind's server and sidecars.
type Kind struct {
	// User runs the server and the sidecars. It must not be root.
	User string `json:"user"`
	// MemoryMax and TasksMax are the cap of each unit, as systemd reads them, such as "2G" and "512".
	MemoryMax string `json:"memoryMax,omitempty"`
	TasksMax  string `json:"tasksMax,omitempty"`
	// Server is the kind's server. Its command, arguments and env values may hold {session}, {project},
	// {workspace}, {home} and {sidecar.<name>.socket}.
	Server Command `json:"server"`
	// Sidecars start before the server, in the order of their names, and stop when the session ends.
	Sidecars map[string]runner.Sidecar `json:"sidecars,omitempty"`
	// SharedTmp gives a session's server and sidecars one private /tmp.
	SharedTmp bool `json:"sharedTmp,omitempty"`
	// Endpoints are the kind's endpoints that run a server of their own, by the endpoint's name in the gateway's
	// config. Another endpoint of the kind runs Server.
	Endpoints map[string]Endpoint `json:"endpoints,omitempty"`
	// Cache and View are the kind's builders: the analysis cache's and a render view's. A shared runner only.
	Cache *Command `json:"cache,omitempty"`
	View  *Command `json:"view,omitempty"`
}

// Endpoint is an endpoint of a kind with a server of its own. It takes the same templates as the kind's server.
type Endpoint = runner.Endpoint

// endpointOf gives the runner's own name of the kind's endpoint name, and its server. The name "" is the project's
// own endpoint, which runs the kind's server.
func (k *Kind) endpointOf(name string) (string, Command, bool) {
	if name == "" {
		return "", k.Server, true
	}
	for n, e := range k.Endpoints {
		if n == name {
			return n, e.Server, true
		}
	}
	return "", Command{}, false
}

// Command is a program and its environment, as in the local runner's config.
type Command = runner.Command

// LoadConfig reads and checks a config file. It does not read the token file: Run does.
func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path comes from the command line of the service.
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return ParseConfig(b)
}

// ParseConfig reads and checks a config. Unknown fields are errors.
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

// completeAll checks and completes each part of the config: the link, the top fields and each kind. It gives the
// problem of each part that has one, so a fix of one problem does not only show the next.
func (c *Config) completeAll() []error {
	var problems []error
	add := func(err error) {
		if err != nil {
			problems = append(problems, err)
		}
	}
	add(c.checkLink())
	add(c.completeTop())
	for _, name := range slices.Sorted(maps.Keys(c.Kinds)) {
		k := c.Kinds[name]
		if !c.Shared && (k.Cache != nil || k.View != nil) {
			add(fmt.Errorf("kind %s: cache and view need a shared runner: builds run on the gateway's host", name))
			continue
		}
		if err := k.complete(name, c.StateDir); err != nil {
			add(fmt.Errorf("kind %s: %w", name, err))
			continue
		}
		c.Kinds[name] = k
	}
	return problems
}

// completeTop checks and completes the fields at the top of the config.
func (c *Config) completeTop() error {
	if c.Shared && c.Name == "" {
		c.Name = SharedName
	}
	switch {
	case c.Shared != (c.Name == SharedName):
		return fmt.Errorf("name %q: the shared runner, and only it, is %s", c.Name, SharedName)
	case !ValidName(c.Name):
		return fmt.Errorf("name %q: use 1 to 63 of a-z, 0-9 and -", c.Name)
	case !filepath.IsAbs(c.TokenFile) || !filepath.IsAbs(c.StateDir):
		return errors.New("tokenFile and stateDir must be absolute paths")
	case c.Group == "":
		return errors.New("group is required")
	case c.ReconnectGrace < 0:
		return errors.New("reconnectGrace is below zero")
	case len(c.Kinds) == 0:
		return errors.New("no kinds")
	}
	if c.ReconnectGrace == 0 {
		c.ReconnectGrace = conf.Duration(DefaultGrace)
	}
	if c.SystemdRun == "" {
		c.SystemdRun = "systemd-run"
	}
	if c.Systemctl == "" {
		c.Systemctl = "systemctl"
	}
	return nil
}

// checkLink checks the gateway's address and how the runner checks its certificate.
func (c *Config) checkLink() error {
	if c.Shared {
		path, ok := strings.CutPrefix(c.Gateway, "unix:")
		switch {
		case !ok || !runner.Clean(path):
			return fmt.Errorf("gateway %q: a shared runner dials unix:/path", c.Gateway)
		case c.Insecure || c.CertSHA256 != "" || c.CAFile != "":
			return errors.New("a shared runner has no TLS: remove insecure, certSha256 and caFile")
		}
		return nil
	}
	u, err := url.Parse(c.Gateway)
	scheme := "https"
	if c.Insecure {
		scheme = "http"
	}
	switch {
	case err != nil || u.Scheme != scheme || u.Port() == "" || u.Path != "" && u.Path != "/":
		return fmt.Errorf("gateway %q: use %s://host:port", c.Gateway, scheme)
	case c.Insecure && (c.CertSHA256 != "" || c.CAFile != ""):
		return errors.New("insecure has no certificate: remove certSha256 and caFile")
	case !c.Insecure && (c.CertSHA256 == "") == (c.CAFile == ""):
		return errors.New("set one of certSha256 and caFile, so the runner can check the gateway")
	case c.CAFile != "" && !filepath.IsAbs(c.CAFile):
		return errors.New("caFile must be an absolute path")
	}
	if c.CertSHA256 == "" {
		return nil // The CA file is read at the start, not in a config check.
	}
	_, err = c.tlsOptions().clientTLS()
	return err
}

// tlsOptions gives the TLS options of the config.
func (c *Config) tlsOptions() TLSOptions {
	u, _ := url.Parse(c.Gateway) // checkLink parsed it.
	host := ""
	if u != nil {
		host = u.Hostname()
	}
	return TLSOptions{ServerName: host, CertSHA256: c.CertSHA256, CAFile: c.CAFile, Insecure: c.Insecure}
}

func (k *Kind) complete(name, stateDir string) error {
	if !ValidName(name) || k.User == "" || k.User == "root" {
		return errors.New("a kind needs a name and a user that is not root")
	}
	if _, err := k.cap(); err != nil {
		return err
	}
	if err := k.checkCommands(); err != nil {
		return err
	}
	if k.SharedTmp && len(k.Sidecars) == 0 {
		return errors.New("sharedTmp needs sidecars: it shares /tmp between the server and its sidecars")
	}
	// The gateway's session ids are short. A probe's id has the kind's name, so it can be long.
	return runner.CompleteSidecars(k.Sidecars, stateDir, longestProbeID(name, k.Endpoints))
}

// checkCommands checks the commands of the kind's server, endpoints and builders.
func (k *Kind) checkCommands() error {
	if !runner.AbsCommand(k.Server.Command) {
		return errors.New("server.command must start with an absolute path")
	}
	for ename, e := range k.Endpoints {
		switch {
		case !runner.ShortName(ename):
			return fmt.Errorf("endpoint %q: use 1 to 32 of a-z, 0-9 and -", ename)
		case !runner.AbsCommand(e.Server.Command):
			return fmt.Errorf("endpoint %s: server.command must start with an absolute path", ename)
		}
	}
	for what, b := range map[string]*Command{"cache": k.Cache, "view": k.View} {
		if b != nil && !runner.AbsCommand(b.Command) {
			return fmt.Errorf("%s.command must start with an absolute path", what)
		}
	}
	return nil
}

// cap gives the kind's limits, the cap of each unit of it.
func (k *Kind) cap() (runner.Limits, error) { return runner.ParseLimits(k.MemoryMax, k.TasksMax) }

// offers gives what the runner tells the gateway about its kinds.
func (c *Config) offers() map[string]Offer {
	out := make(map[string]Offer, len(c.Kinds))
	for name, k := range c.Kinds {
		limits, _ := k.cap() // complete checked it.
		out[name] = Offer{Cap: limits, Sidecars: slices.Sorted(maps.Keys(k.Sidecars)), Endpoints: slices.Sorted(maps.Keys(k.Endpoints))}
	}
	return out
}

// probeID is the session id of the probe of a kind's endpoint. The probe of the project's own endpoint has none. A
// kind's name has no "_", so the id is not that of another kind's probe.
func probeID(kind, endpoint string) string {
	if endpoint == "" {
		return "probe-" + kind
	}
	return "probe-" + kind + "_" + endpoint
}

// longestProbeID is the longest id of the kind's probes: its own, and one for each endpoint with a server of its own.
func longestProbeID(kind string, endpoints map[string]Endpoint) string {
	longest := ""
	for e := range endpoints {
		if len(e) > len(longest) {
			longest = e
		}
	}
	return probeID(kind, longest)
}
