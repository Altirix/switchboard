package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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

// Config is the gateway's config file, written by the NixOS module (docs/gateway.md).
type Config struct {
	// Listen is the address of the MCP listener, such as "127.0.0.1:8411".
	Listen string `json:"listen"`
	// StateDir holds the session directories. It must survive a reboot (docs/design.md, section 5.7).
	StateDir string `json:"stateDir"`
	// AllowedOrigins lists the browser origins that may call the gateway. A request without an Origin header is
	// always allowed: agents send none.
	AllowedOrigins []string `json:"allowedOrigins,omitempty"`
	// MaxBody is the largest request body in bytes.
	MaxBody  int64     `json:"maxBody,omitempty"`
	Projects []Project `json:"projects"`
}

// Project is one project and the MCP server that its sessions run.
type Project struct {
	Name string `json:"name"`
	// Command is the server's absolute path, then its arguments.
	Command []string `json:"command"`
	// Env is the whole environment of the server. The gateway adds the SWITCHBOARD_ variables.
	Env         map[string]string `json:"env,omitempty"`
	IdleTimeout Duration          `json:"idleTimeout,omitempty"`
	CallTimeout Duration          `json:"callTimeout,omitempty"`
	StopGrace   Duration          `json:"stopGrace,omitempty"`
	MaxSessions int               `json:"maxSessions,omitempty"`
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

var projectName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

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
	if len(c.Projects) == 0 {
		return errors.New("no projects")
	}
	seen := map[string]bool{}
	for i := range c.Projects {
		p := &c.Projects[i]
		if err := p.complete(); err != nil {
			return fmt.Errorf("project %d: %w", i, err)
		}
		if seen[p.Name] {
			return fmt.Errorf("project %q is given twice", p.Name)
		}
		seen[p.Name] = true
	}
	return nil
}

func (p *Project) complete() error {
	if !projectName.MatchString(p.Name) {
		return fmt.Errorf("name %q: use 1 to 63 of a-z, 0-9 and -, starting with a letter or digit", p.Name)
	}
	if len(p.Command) == 0 || !filepath.IsAbs(p.Command[0]) {
		return fmt.Errorf("%s: command must start with an absolute path", p.Name)
	}
	setDefault(&p.IdleTimeout, DefaultIdleTimeout)
	setDefault(&p.CallTimeout, DefaultCallTimeout)
	setDefault(&p.StopGrace, DefaultStopGrace)
	if p.MaxSessions <= 0 {
		p.MaxSessions = DefaultMaxSessions
	}
	return nil
}

func setDefault(d *Duration, v time.Duration) {
	if *d <= 0 {
		*d = Duration(v)
	}
}
