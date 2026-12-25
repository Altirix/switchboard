package edge

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/calllog"
	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/names"
)

const (
	// AddressSystemd is the address of a listener whose socket systemd opened. FileDescriptorName of the socket unit is
	// the listener's name.
	AddressSystemd = "systemd"
	defaultTimeout = 2 * time.Minute
	maxTimeout     = 24 * time.Hour
)

// Config is the config of the edge role (docs/edge.md, section 2).
type Config struct {
	// Listeners are the sockets for clients, by name.
	Listeners map[string]Listener `json:"listeners"`
	// Metrics is the loopback address of /metrics. Empty means none.
	Metrics string `json:"metrics,omitempty"`
	// Servers are the MCP servers, by name.
	Servers map[string]ServerConfig `json:"servers"`
	// Paths are the MCP endpoints for clients, by URL path.
	Paths map[string]PathConfig `json:"paths"`
	// AllowedOrigins lists the browser origins that may call the edge. A request without an Origin header is allowed.
	AllowedOrigins []string `json:"allowedOrigins,omitempty"`
	// CallLog is what the log holds of each tools/call.
	CallLog calllog.Mode `json:"callLog,omitempty"`
}

// Listener is one socket for clients. Who can connect to it is trusted to name the client.
type Listener struct {
	// Address is AddressSystemd, or a loopback host:port.
	Address string `json:"address"`
	// Client is the name of each caller of this listener. Without it, the header X-MCP-Client names the caller.
	Client string `json:"client,omitempty"`
}

// ServerConfig is an MCP server that the edge calls.
type ServerConfig struct {
	// URL is the server's MCP endpoint (Streamable HTTP).
	URL string `json:"url"`
	// Deny are the tools that no client sees or calls.
	Deny []string `json:"deny,omitempty"`
}

// PathConfig is an MCP endpoint for clients.
type PathConfig struct {
	// Servers are the servers of the endpoint, in the order of its tools. With more than one, each tool's name is
	// <server>_<tool>.
	Servers []string `json:"servers"`
	// Timeout is the most time that a tool call may take.
	Timeout conf.Duration `json:"timeout,omitempty"`
	// RequestsPerMinute is how many requests each client may make. 0 means no limit.
	RequestsPerMinute int `json:"requestsPerMinute,omitempty"`
}

// LoadConfig reads and checks the config file.
func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path comes from the command line of the service.
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return ParseConfig(b)
}

// ParseConfig reads and checks a config. Unknown fields are errors. The error joins each problem.
func ParseConfig(b []byte) (Config, error) {
	var c Config
	if err := conf.Decode(b, &c); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	if problems := c.complete(); len(problems) > 0 {
		for i, p := range problems {
			problems[i] = fmt.Errorf("config: %w", p)
		}
		return Config{}, errors.Join(problems...)
	}
	return c, nil
}

// complete sets the defaults and gives each problem of the config.
func (c *Config) complete() []error {
	var problems []error
	add := func(format string, args ...any) { problems = append(problems, fmt.Errorf(format, args...)) }
	if err := c.CallLog.Complete(); err != nil {
		add("%w", err)
	}
	if c.Metrics != "" && !loopback(c.Metrics) {
		add("metrics %q: use a loopback address and a port", c.Metrics)
	}
	if len(c.Listeners) == 0 {
		add("listeners is empty")
	}
	for _, name := range slices.Sorted(maps.Keys(c.Listeners)) {
		l := c.Listeners[name]
		if !names.Valid(name) {
			add("listener %q: use 1 to 63 of a-z, 0-9 and - as the name", name)
		}
		if l.Address != AddressSystemd && !loopback(l.Address) {
			add("listener %s: address %q: use %s, or a loopback address and a port", name, l.Address, AddressSystemd)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Servers)) {
		if err := c.Servers[name].check(name); err != nil {
			problems = append(problems, err)
		}
	}
	if len(c.Paths) == 0 {
		add("paths is empty")
	}
	for _, path := range slices.Sorted(maps.Keys(c.Paths)) {
		p := c.Paths[path]
		if err := p.complete(path, c.Servers); err != nil {
			add("path %s: %w", path, err)
		}
		c.Paths[path] = p
	}
	return problems
}

func (c ServerConfig) check(name string) error {
	if !names.Valid(name) {
		return fmt.Errorf("server %q: use 1 to 63 of a-z, 0-9 and - as the name", name)
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("server %s: url: use http or https, a host and a path, with no user", name)
	}
	return nil
}

func (p *PathConfig) complete(path string, servers map[string]ServerConfig) error {
	if u, err := url.Parse(path); err != nil || !strings.HasPrefix(path, "/") || u.Path != path || strings.ContainsAny(path, "{}%") {
		return errors.New("use a plain path that starts with /")
	}
	if len(p.Servers) == 0 {
		return errors.New("servers is empty")
	}
	for i, name := range p.Servers {
		if _, ok := servers[name]; !ok {
			return fmt.Errorf("there is no server %q", name)
		}
		if slices.Contains(p.Servers[:i], name) {
			return fmt.Errorf("server %s is there twice", name)
		}
	}
	if p.Timeout == 0 {
		p.Timeout = conf.Duration(defaultTimeout)
	}
	if t := time.Duration(p.Timeout); t < time.Second || t > maxTimeout {
		return fmt.Errorf("timeout %s: use 1s to %s", p.Timeout, maxTimeout)
	}
	if p.RequestsPerMinute < 0 {
		return fmt.Errorf("requestsPerMinute %d is negative", p.RequestsPerMinute)
	}
	return nil
}

// loopback reports whether addr is a loopback IP address with a port.
func loopback(addr string) bool {
	ap, err := netip.ParseAddrPort(addr)
	return err == nil && ap.Addr().IsLoopback()
}
